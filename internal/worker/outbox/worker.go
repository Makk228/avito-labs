// Package outbox publishes durable events while holding SKIP LOCKED row locks.
package outbox

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Makk228/avito-labs/internal/domain/event"
	"github.com/Makk228/avito-labs/internal/infra/retry"
)

type Config struct {
	PollInterval, PublishTimeout time.Duration
	BatchSize                    int
	Topic                        string
	Backoff                      retry.Policy
}
type Worker struct {
	repo      repository
	tx        transactions
	publisher publisher
	cfg       Config
	log       *slog.Logger
	pending   metric.Int64Gauge
	published metric.Int64Counter
	age       metric.Float64Histogram
}

func New(repo repository, tx transactions, pub publisher, cfg Config, meter metric.Meter, log *slog.Logger) (*Worker, error) {
	if cfg.PollInterval <= 0 || cfg.PublishTimeout <= 0 || cfg.BatchSize <= 0 || cfg.Topic == "" {
		return nil, fmt.Errorf("invalid outbox configuration")
	}
	if err := cfg.Backoff.Validate(); err != nil {
		return nil, err
	}
	pending, err := meter.Int64Gauge("tripgo.outbox.pending")
	if err != nil {
		return nil, err
	}
	published, err := meter.Int64Counter("tripgo.outbox.published")
	if err != nil {
		return nil, err
	}
	age, err := meter.Float64Histogram("tripgo.outbox.age", metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	return &Worker{repo: repo, tx: tx, publisher: pub, cfg: cfg, log: log, pending: pending, published: published, age: age}, nil
}

func (w *Worker) Run(ctx context.Context) {
	w.log.InfoContext(ctx, "outbox publisher started")
	defer w.log.InfoContext(ctx, "outbox publisher stopped")
	ticker := time.NewTicker(w.cfg.PollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if err := w.Once(ctx); err != nil && ctx.Err() == nil {
			w.log.ErrorContext(ctx, "outbox batch failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) Once(ctx context.Context) error {
	// Each batch is bounded; locks live through publish and its DB acknowledgement.
	err := w.tx.Do(ctx, func(ctx context.Context) error {
		events, err := w.repo.Claim(ctx, w.cfg.BatchSize)
		if err != nil {
			return err
		}
		for _, e := range events {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := w.send(ctx, e); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	count, age, err := w.repo.Stats(ctx)
	if err != nil {
		return err
	}
	w.pending.Record(ctx, count)
	w.age.Record(ctx, age)
	return nil
}

func (w *Worker) send(ctx context.Context, e event.Record) error {
	record := &kgo.Record{Topic: w.cfg.Topic, Key: []byte(e.AggregateID.String()), Value: e.Payload, Headers: []kgo.RecordHeader{
		{Key: "event_id", Value: []byte(e.ID.String())}, {Key: "event_type", Value: []byte(e.EventType)}, {Key: "content-type", Value: []byte("application/json")},
	}}
	attempt, cancel := context.WithTimeout(ctx, w.cfg.PublishTimeout)
	err := w.publisher.Publish(attempt, record)
	cancel()
	result := "ok"
	if err != nil {
		result = "error"
	}
	w.published.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		w.log.WarnContext(ctx, "outbox publication deferred", "event_id", e.ID, "error", err)
		delay := w.cfg.Backoff.Delay(e.Attempts, rand.Float64()) // #nosec G404 -- retry scheduling only.
		return w.repo.Failed(ctx, e.ID, delay, err)
	}
	return w.repo.Published(ctx, e.ID)
}
