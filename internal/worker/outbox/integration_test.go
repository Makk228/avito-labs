//go:build integration

package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	pgcontainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/mock/gomock"

	"github.com/Makk228/avito-labs/internal/domain/event"
	"github.com/Makk228/avito-labs/internal/domain/trip"
	"github.com/Makk228/avito-labs/internal/infra/kafka"
	"github.com/Makk228/avito-labs/internal/infra/postgres"
	"github.com/Makk228/avito-labs/internal/infra/postgres/transaction"
	"github.com/Makk228/avito-labs/internal/infra/retry"
	"github.com/Makk228/avito-labs/internal/infra/system"
	"github.com/Makk228/avito-labs/internal/model"
	repo "github.com/Makk228/avito-labs/internal/repository/outbox"
	triprepo "github.com/Makk228/avito-labs/internal/repository/trip"
	"github.com/Makk228/avito-labs/internal/usecase/trip/finish"
)

type completionMetrics struct{}

func (completionMetrics) Completed(context.Context) {}

type fixture struct {
	pool  *pgxpool.Pool
	repo  *repo.Repository
	tx    *transaction.TxManager
	trips *triprepo.TripRepository
}

func database(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		container, err := pgcontainer.Run(ctx, "postgres:17-alpine", pgcontainer.WithDatabase("lab5"), pgcontainer.WithUsername("lab5"), pgcontainer.WithPassword("lab5"), pgcontainer.BasicWaitStrategies())
		require.NoError(t, err)
		testcontainers.CleanupContainer(t, container)
		url, err = container.ConnectionString(ctx, "sslmode=disable")
		require.NoError(t, err)
	}
	admin, err := pgxpool.New(ctx, url)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	schema := pgx.Identifier{"lab5_" + uuid.NewString()}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	cfg, err := pgxpool.ParseConfig(url)
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, postgres.Migrate(ctx, pool, "up", testLog()))
	return fixture{pool: pool, repo: repo.New(pool, 3*time.Second), tx: transaction.NewTxManager(pool, 3*time.Second), trips: triprepo.NewTripRepository(pool, 3*time.Second)}
}

func (f fixture) active(t *testing.T) model.Trip {
	t.Helper()
	v := model.Trip{ID: uuid.New(), UserID: uuid.New(), DriverID: uuid.New(), Price: 100, StartedAt: time.Now().UTC().Add(-time.Minute), Status: trip.StatusActive}
	require.NoError(t, f.trips.Create(context.Background(), v))
	return v
}

func (f fixture) finish(t *testing.T, id uuid.UUID) error {
	t.Helper()
	uc := finish.New(finish.Dependencies{Transactions: f.tx, Trips: f.trips, Clock: system.Runtime{}, Logger: testLog(), Metrics: completionMetrics{}, Events: f.repo})
	_, err := uc.Finish(context.Background(), id)
	return err
}

func (f fixture) enqueue(t *testing.T, id uuid.UUID) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	v := model.Trip{ID: id, UserID: uuid.New(), DriverID: uuid.New(), FinishedAt: &now, StartedAt: now.Add(-time.Minute)}
	require.NoError(t, f.tx.Do(context.Background(), func(ctx context.Context) error { return f.repo.Enqueue(ctx, v) }))
	var eventID uuid.UUID
	require.NoError(t, f.pool.QueryRow(context.Background(), "SELECT id FROM outbox_events WHERE aggregate_id=$1 ORDER BY created_at DESC,id DESC LIMIT 1", id).Scan(&eventID))
	return eventID
}

func worker(t *testing.T, f fixture, pub publisher) *Worker {
	t.Helper()
	w, err := New(f.repo, f.tx, pub, testConfig(), noop.NewMeterProvider().Meter("test"), testLog())
	require.NoError(t, err)
	return w
}

func TestOutboxAtomicCompletion(t *testing.T) {
	f := database(t)
	ctx := context.Background()
	v := f.active(t)
	require.NoError(t, f.finish(t, v.ID))
	var payload []byte
	var id uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT id,payload FROM outbox_events WHERE aggregate_id=$1", v.ID).Scan(&id, &payload))
	var completed event.Completed
	require.NoError(t, json.Unmarshal(payload, &completed))
	require.Equal(t, id.String(), completed.EventID)
	require.Equal(t, v.ID, completed.TripID)
	require.Equal(t, v.Price, completed.Price)
	// The event cannot be inserted, so the trip and status history must roll back.
	_, err := f.pool.Exec(ctx, "ALTER TABLE outbox_events ADD CONSTRAINT reject_new CHECK (false) NOT VALID")
	require.NoError(t, err)
	other := f.active(t)
	require.Error(t, f.finish(t, other.ID))
	got, err := f.trips.Get(ctx, other.ID)
	require.NoError(t, err)
	require.Equal(t, trip.StatusActive, got.Status)
	var count int
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM trip_status_history WHERE trip_id=$1", other.ID).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM outbox_events WHERE aggregate_id=$1", other.ID).Scan(&count))
	require.Zero(t, count)
}

func TestOutboxParallelPublishersPreserveOrder(t *testing.T) {
	f := database(t)
	ctx := context.Background()
	id := uuid.New()
	first := f.enqueue(t, id)
	second := f.enqueue(t, id)
	other := f.enqueue(t, uuid.New())
	ctrl := gomock.NewController(t)
	pub1 := NewMockpublisher(ctrl)
	pub2 := NewMockpublisher(ctrl)
	entered, release := make(chan struct{}), make(chan struct{})
	pub1.EXPECT().Publish(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, r *kgo.Record) error {
		require.Contains(t, string(r.Value), first.String())
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	// The first worker locks only one row, leaving independent aggregates available.
	w1 := worker(t, f, pub1)
	w1.cfg.BatchSize = 1
	w2 := worker(t, f, pub2)
	done := make(chan error, 1)
	go func() { done <- w1.Once(ctx) }()
	<-entered
	pub2.EXPECT().Publish(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *kgo.Record) error {
		require.Contains(t, string(r.Value), other.String())
		return nil
	})
	require.NoError(t, w2.Once(ctx))
	close(release)
	require.NoError(t, <-done)
	pub2.EXPECT().Publish(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r *kgo.Record) error {
		require.Contains(t, string(r.Value), second.String())
		return nil
	})
	require.NoError(t, w2.Once(ctx))
	require.NoError(t, w2.Once(ctx))
	count, _, err := f.repo.Stats(ctx)
	require.NoError(t, err)
	require.Zero(t, count)
}

func TestOutboxFailureIsDeferred(t *testing.T) {
	f := database(t)
	ctx := context.Background()
	id := f.enqueue(t, uuid.New())
	pub := NewMockpublisher(gomock.NewController(t))
	failure := errors.New("broker unavailable")
	pub.EXPECT().Publish(gomock.Any(), gomock.Any()).Return(failure).Times(1)
	w := worker(t, f, pub)
	require.NoError(t, w.Once(ctx))
	require.NoError(t, w.Once(ctx))
	var attempts int
	var last string
	var pending, delayed bool
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT attempts,last_error,published_at IS NULL,next_attempt_at>clock_timestamp() FROM outbox_events WHERE id=$1", id).Scan(&attempts, &last, &pending, &delayed))
	require.Equal(t, 1, attempts)
	require.Equal(t, failure.Error(), last)
	require.True(t, pending)
	require.True(t, delayed)
}

func TestOutboxMigrationRollback(t *testing.T) {
	f := database(t)
	ctx := context.Background()
	require.NoError(t, postgres.Migrate(ctx, f.pool, "down", testLog()))
	var exists bool
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT to_regclass('outbox_events') IS NOT NULL").Scan(&exists))
	require.False(t, exists)
	require.NoError(t, postgres.Migrate(ctx, f.pool, "up", testLog()))
	f.enqueue(t, uuid.New())
}

func TestOutboxRealBrokerRecovery(t *testing.T) {
	addr := os.Getenv("LAB5_TEST_BROKERS")
	name := os.Getenv("LAB5_TEST_KAFKA_CONTAINER")
	if addr == "" || name != "codex-lab5-kafka-check" {
		t.Skip("set LAB5_TEST_BROKERS and LAB5_TEST_KAFKA_CONTAINER for isolated Kafka outage test")
	}
	f := database(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	topic := "outbox-" + uuid.NewString()
	b, err := kafka.New([]string{addr}, topic+"-group", topic, topic+"-commands", testLog(), noop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close(context.Background())) }()
	req := kmsg.NewPtrCreateTopicsRequest()
	req.Topics = []kmsg.CreateTopicsRequestTopic{{Topic: topic, NumPartitions: 1, ReplicationFactor: 1}}
	response, err := req.RequestWith(ctx, b.Client)
	require.NoError(t, err)
	require.Zero(t, response.Topics[0].ErrorCode)
	b.Retry, err = retry.New(testConfig().Backoff, noop.NewMeterProvider().Meter("test"), testLog())
	require.NoError(t, err)
	require.NoError(t, b.Publish(ctx, &kgo.Record{Topic: topic, Value: []byte("warmup")}))
	v := f.active(t)
	require.NoError(t, exec.CommandContext(ctx, "docker", "pause", "codex-lab5-kafka-check").Run())
	paused := true
	defer func() {
		if paused {
			require.NoError(t, exec.Command("docker", "unpause", "codex-lab5-kafka-check").Run())
		}
	}()
	require.NoError(t, f.finish(t, v.ID))
	w := worker(t, f, b)
	w.cfg.Topic = topic
	started := time.Now()
	require.NoError(t, w.Once(ctx))
	require.Less(t, time.Since(started), 3*time.Second, "in-flight Kafka request must not exceed the publish budget")
	var eventID uuid.UUID
	var pending bool
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT id,published_at IS NULL FROM outbox_events WHERE aggregate_id=$1", v.ID).Scan(&eventID, &pending))
	require.True(t, pending)
	require.NoError(t, exec.CommandContext(ctx, "docker", "unpause", "codex-lab5-kafka-check").Run())
	paused = false
	// Advance the persisted retry schedule instead of sleeping in the test.
	_, err = f.pool.Exec(ctx, "UPDATE outbox_events SET next_attempt_at=clock_timestamp() WHERE id=$1", eventID)
	require.NoError(t, err)
	require.NoError(t, w.Once(ctx))
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT published_at IS NULL FROM outbox_events WHERE id=$1", eventID).Scan(&pending))
	require.False(t, pending)
	reader, err := kgo.NewClient(kgo.SeedBrokers(addr), kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	require.NoError(t, err)
	defer reader.Close()
	for {
		fetches := reader.PollRecords(ctx, 10)
		require.NoError(t, ctx.Err())
		for _, record := range fetches.Records() {
			if string(record.Key) == v.ID.String() {
				require.Contains(t, string(record.Value), eventID.String())
				return
			}
		}
	}
}
