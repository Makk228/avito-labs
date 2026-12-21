//go:build integration

package tripcommands_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Makk228/avito-labs/internal/consumer/tripcommands"
	broker "github.com/Makk228/avito-labs/internal/infra/kafka"
	"github.com/Makk228/avito-labs/internal/infra/postgres"
	"github.com/Makk228/avito-labs/internal/infra/postgres/transaction"
	"github.com/Makk228/avito-labs/internal/infra/retry"
	"github.com/Makk228/avito-labs/internal/infra/system"
	"github.com/Makk228/avito-labs/internal/model"
	"github.com/Makk228/avito-labs/internal/repository/commands"
	"github.com/Makk228/avito-labs/internal/repository/idempotency"
	outboxrepo "github.com/Makk228/avito-labs/internal/repository/outbox"
	triprepo "github.com/Makk228/avito-labs/internal/repository/trip"
	"github.com/Makk228/avito-labs/internal/usecase/trip/command"
	"github.com/Makk228/avito-labs/internal/usecase/trip/create"
	"github.com/Makk228/avito-labs/internal/usecase/trip/finish"
	outboxworker "github.com/Makk228/avito-labs/internal/worker/outbox"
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
	admin, err := pgxpool.New(ctx, dbURL)
	require.NoError(t, err)
	defer admin.Close()
	schema := pgx.Identifier{"consumer_" + uuid.NewString()}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	defer func() {
		_, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	}()
	poolConfig, err := pgxpool.ParseConfig(dbURL)
	require.NoError(t, err)
	poolConfig.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	require.NoError(t, err)
	defer pool.Close()
	failure := make(chan struct{}, 1)
	log := slog.New(slog.NewTextHandler(recoveryLog{failed: failure}, nil))
	metricsReader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(metricsReader))
	defer func() { require.NoError(t, provider.Shutdown(context.Background())) }()
	meter := provider.Meter("test")
	require.NoError(t, postgres.Migrate(ctx, pool, "up", log))
	prefix := "lab4-" + uuid.NewString()
	events, topic, dlq := prefix+"-events", prefix+"-commands", prefix+"-dlq"
	b, err := broker.New([]string{addr}, prefix, events, topic, log, meter)
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close(context.Background())) }()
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
	processor := &command.Usecase{Transactions: tx, Inbox: commands.New(pool, 3*time.Second), Create: creator}
	gate := &gatedProcessor{base: processor, started: make(chan struct{}), release: make(chan struct{})}
	var active tripcommands.Processor = processor
	const kafkaContainer = "codex-lab4-kafka-check"
	outage := os.Getenv("LAB4_TEST_KAFKA_CONTAINER") == kafkaContainer
	if outage {
		active = gate
	}
	c, err := tripcommands.New(b.Client, active, dlq, log, b.Publish, meter)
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
	if outage {
		select {
		case <-gate.started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		require.NoError(t, exec.CommandContext(ctx, "docker", "pause", kafkaContainer).Run())
		paused := true
		defer func() {
			if paused {
				require.NoError(t, exec.Command("docker", "unpause", kafkaContainer).Run())
			}
		}()
		close(gate.release)
		select {
		case <-failure:
		case <-ctx.Done():
			t.Fatal("commit did not report outage")
		}
		select {
		case <-done:
			t.Fatal("consumer exited on broker failure")
		default:
		}
		require.NoError(t, exec.CommandContext(ctx, "docker", "unpause", kafkaContainer).Run())
		paused = false
	}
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
	eventsRepo := outboxrepo.New(pool, 3*time.Second)
	finisher := finish.New(finish.Dependencies{Transactions: tx, Trips: trips, Clock: runtime, Logger: log, Metrics: metrics{}, Events: eventsRepo})
	_, err = finisher.Finish(ctx, tripID)
	require.NoError(t, err)
	publisher, err := outboxworker.New(eventsRepo, tx, b, outboxworker.Config{PollInterval: time.Second, PublishTimeout: 5 * time.Second, BatchSize: 100, Topic: events, Backoff: retry.Policy{MaxAttempts: 3, Initial: time.Second, Max: time.Minute, Multiplier: 2, Jitter: 0.2}}, meter, log)
	require.NoError(t, err)
	require.NoError(t, publisher.Once(ctx))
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
	assertMetrics(t, ctx, metricsReader)

	assertInboxTransactions(t, ctx, processor, pool, finisher)
}

type recoveryLog struct{ failed chan struct{} }

func (w recoveryLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("broker operation failed")) {
		select {
		case w.failed <- struct{}{}:
		default:
		}
	}
	return io.Discard.Write(p)
}

type gatedProcessor struct {
	base             tripcommands.Processor
	once             sync.Once
	started, release chan struct{}
}

func (p *gatedProcessor) Execute(ctx context.Context, id uuid.UUID, in model.NewTrip) (string, error) {
	result, err := p.base.Execute(ctx, id, in)
	p.once.Do(func() {
		close(p.started)
		select {
		case <-p.release:
		case <-ctx.Done():
		}
	})
	return result, err
}

func assertMetrics(t *testing.T, ctx context.Context, metricsReader *metric.ManualReader) {
	t.Helper()
	require.Eventually(t, func() bool {
		var snapshot metricdata.ResourceMetrics
		if err := metricsReader.Collect(ctx, &snapshot); err != nil {
			return false
		}
		sums := map[string]int64{}
		lag := int64(-1)
		for _, scope := range snapshot.ScopeMetrics {
			for _, m := range scope.Metrics {
				switch data := m.Data.(type) {
				case metricdata.Sum[int64]:
					for _, p := range data.DataPoints {
						result, _ := p.Attributes.Value("result")
						sums[m.Name+":"+result.AsString()] += p.Value
					}
				case metricdata.Gauge[int64]:
					if m.Name == "tripgo.consumer.lag" && len(data.DataPoints) == 1 {
						lag = data.DataPoints[0].Value
					}
				}
			}
		}
		return lag == 0 && sums["tripgo.commands.consumed:ok"] == 2 && sums["tripgo.commands.consumed:duplicate"] == 1 && sums["tripgo.commands.consumed:dlq"] == 1 && sums["tripgo.events.published:ok"] == 1
	}, 10*time.Second, 100*time.Millisecond, "commits and group lag must converge to zero")
}

func assertInboxTransactions(t *testing.T, ctx context.Context, processor *command.Usecase, pool *pgxpool.Pool, finisher *finish.Usecase) {
	t.Helper()
	var err error
	// Concurrent redelivery uses one database transaction per invocation.
	concurrentID := uuid.New()
	input := model.NewTrip{UserID: uuid.New(), DriverID: uuid.New(), Price: 10}
	var wg sync.WaitGroup
	results := make(chan string, 8)
	failures := make(chan error, 8)
	for range 8 {
		wg.Go(func() { result, err := processor.Execute(ctx, concurrentID, input); results <- result; failures <- err })
	}
	wg.Wait()
	close(results)
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	successes, duplicates := 0, 0
	for result := range results {
		switch result {
		case "ok":
			successes++
		case "duplicate":
			duplicates++
		}
	}
	require.Equal(t, 1, successes)
	require.Equal(t, 7, duplicates)
	// A busy driver rolls back the inbox write, so the same command can succeed later.
	retryID := uuid.New()
	_, err = processor.Execute(ctx, retryID, input)
	require.Error(t, err)
	var recorded bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM processed_commands WHERE command_id=$1)", retryID).Scan(&recorded))
	require.False(t, recorded)
	var activeID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, "SELECT trip_id FROM processed_commands WHERE command_id=$1", concurrentID).Scan(&activeID))
	_, err = finisher.Finish(ctx, activeID)
	require.NoError(t, err)
	result, err := processor.Execute(ctx, retryID, input)
	require.NoError(t, err)
	require.Equal(t, "ok", result)
}
