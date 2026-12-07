//go:build integration

package tripcommands_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/Makk228/avito-labs/internal/consumer/tripcommands"
	broker "github.com/Makk228/avito-labs/internal/infra/kafka"
	"github.com/Makk228/avito-labs/internal/infra/postgres"
	"github.com/Makk228/avito-labs/internal/infra/postgres/transaction"
	"github.com/Makk228/avito-labs/internal/infra/system"
	"github.com/Makk228/avito-labs/internal/model"
	"github.com/Makk228/avito-labs/internal/repository/commands"
	"github.com/Makk228/avito-labs/internal/repository/idempotency"
	triprepo "github.com/Makk228/avito-labs/internal/repository/trip"
	"github.com/Makk228/avito-labs/internal/usecase/trip/command"
	"github.com/Makk228/avito-labs/internal/usecase/trip/create"
	"github.com/Makk228/avito-labs/internal/usecase/trip/finish"
)

type metrics struct{}

func (metrics) Created(context.Context)   {}
func (metrics) Completed(context.Context) {}
func TestKafkaInboxAndDLQ(t *testing.T) {
	dbURL := os.Getenv("LAB4_TEST_DATABASE_URL")
	addr := os.Getenv("LAB4_TEST_BROKERS")
	if dbURL == "" || addr == "" {
		t.Skip("set LAB4_TEST_DATABASE_URL and LAB4_TEST_BROKERS")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dbURL)
	require.NoError(t, err)
	defer pool.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, postgres.Migrate(ctx, pool, "up", log))
	prefix := "lab4-" + uuid.NewString()
	events, topic, dlq := prefix+"-events", prefix+"-commands", prefix+"-dlq"
	b, err := broker.New([]string{addr}, prefix, events, topic, log, noop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	defer b.Client.Close()
	req := kmsg.NewPtrCreateTopicsRequest()
	for _, name := range []string{events, topic, dlq} {
		req.Topics = append(req.Topics, kmsg.CreateTopicsRequestTopic{Topic: name, NumPartitions: 3, ReplicationFactor: 1})
	}
	response, err := req.RequestWith(ctx, b.Client)
	require.NoError(t, err)
	for _, topic := range response.Topics {
		require.Zero(t, topic.ErrorCode)
	}
	tx := transaction.NewTxManager(pool, 3*time.Second)
	trips := triprepo.NewTripRepository(pool, 3*time.Second)
	runtime := system.Runtime{}
	creator := create.New(create.Dependencies{Transactions: tx, Trips: trips, Idempotency: idempotency.NewIdempotencyRepository(pool, 3*time.Second), Clock: runtime, IDs: runtime, Logger: log, Metrics: metrics{}}, create.Config{KeyTTL: time.Hour})
	processor := &command.Usecase{Transactions: tx, Inbox: &commands.Inbox{Pool: pool}, Create: creator}
	c, err := tripcommands.New(b.Client, processor, dlq, log, b.Publish, noop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); c.Run(runCtx) }()
	defer func() {
		stop()
		select {
		case <-done:
		case <-time.After(12 * time.Second):
			t.Error("consumer did not stop")
		}
	}()
	driver := uuid.New()
	cmd := tripcommands.Command{CommandID: uuid.New(), NewTrip: model.NewTrip{UserID: uuid.New(), DriverID: driver, Price: 1500}, IssuedAt: time.Now().UTC()}
	value, err := json.Marshal(cmd)
	require.NoError(t, err)
	// Same command twice, malformed message, then another valid command on the same key.
	records := []*kgo.Record{{Topic: topic, Key: []byte(driver.String()), Value: value}, {Topic: topic, Key: []byte(driver.String()), Value: value}, {Topic: topic, Key: []byte(driver.String()), Value: []byte("broken")}}
	require.NoError(t, b.Client.ProduceSync(ctx, records...).FirstErr())
	require.Eventually(t, func() bool {
		var n int
		return pool.QueryRow(ctx, "SELECT count(*) FROM processed_commands WHERE command_id=$1", cmd.CommandID).Scan(&n) == nil && n == 1
	}, 10*time.Second, 50*time.Millisecond)
	// Inbox keeps exactly one trip, and both command copies share one outcome.
	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM trips WHERE driver_id=$1", driver).Scan(&count))
	require.Equal(t, 1, count)
	reader, err := kgo.NewClient(kgo.SeedBrokers(addr), kgo.ConsumeTopics(dlq, events), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	require.NoError(t, err)
	defer reader.Close()
	var tripID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT trip_id FROM processed_commands WHERE command_id=$1", cmd.CommandID).Scan(&tripID))
	finisher := &broker.Finisher{Base: finish.New(finish.Dependencies{Transactions: tx, Trips: trips, Clock: runtime, Logger: log, Metrics: metrics{}}), Broker: b}
	_, err = finisher.Finish(ctx, tripID)
	require.NoError(t, err)
	cmd.CommandID = uuid.New()
	value, err = json.Marshal(cmd)
	require.NoError(t, err)
	require.NoError(t, b.Client.ProduceSync(ctx, &kgo.Record{Topic: topic, Key: []byte(driver.String()), Value: value}).FirstErr())
	require.Eventually(t, func() bool {
		var n int
		return pool.QueryRow(ctx, "SELECT count(*) FROM processed_commands WHERE command_id=$1", cmd.CommandID).Scan(&n) == nil && n == 1
	}, 10*time.Second, 50*time.Millisecond)
	foundDLQ, foundEvent := false, false
	for !foundDLQ || !foundEvent {
		fetch := reader.PollRecords(ctx, 10)
		require.NoError(t, fetch.Err())
		for _, r := range fetch.Records() {
			switch r.Topic {
			case dlq:
				require.Equal(t, "broken", string(r.Value))
				require.GreaterOrEqual(t, len(r.Headers), 6)
				foundDLQ = true
			case events:
				var event broker.Completed
				require.NoError(t, json.Unmarshal(r.Value, &event))
				require.Equal(t, tripID, event.TripID)
				foundEvent = true
			}
		}
	}
}
