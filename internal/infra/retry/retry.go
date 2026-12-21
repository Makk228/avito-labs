// Package retry implements bounded, cancellable exponential backoff.
package retry

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type Policy struct {
	MaxAttempts        int
	Initial, Max       time.Duration
	Multiplier, Jitter float64
}

func (p Policy) Validate() error {
	if p.MaxAttempts < 1 || p.Initial <= 0 || p.Max < p.Initial || math.IsNaN(p.Multiplier) || math.IsInf(p.Multiplier, 0) || p.Multiplier < 1 || math.IsNaN(p.Jitter) || p.Jitter <= 0 || p.Jitter > 1 {
		return fmt.Errorf("invalid retry policy")
	}
	return nil
}

// Delay takes a zero-based failure index. Random is in [0,1); the final
// delay, including jitter, never exceeds Max.
func (p Policy) Delay(failure int, random float64) time.Duration {
	base := math.Min(float64(p.Max), float64(p.Initial)*math.Pow(p.Multiplier, float64(failure)))
	return time.Duration(math.Min(float64(p.Max), base*(1+p.Jitter*(2*random-1))))
}

type (
	Classifier func(error) (retryable bool, retryAfter time.Duration)
	Retry      struct {
		Policy Policy
		count  metric.Int64Counter
		log    *slog.Logger
	}
)

func New(p Policy, meter metric.Meter, log *slog.Logger) (*Retry, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	count, err := meter.Int64Counter("tripgo.retry.attempts")
	if err != nil {
		return nil, err
	}
	return &Retry{Policy: p, count: count, log: log}, nil
}

func (r *Retry) record(ctx context.Context, operation, outcome string) {
	r.count.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("outcome", outcome)))
}

func (r *Retry) Do(ctx context.Context, operation string, fn func(context.Context) error, classify Classifier) error {
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn(ctx)
		if err == nil {
			r.record(ctx, operation, "success")
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		again, after := classify(err)
		if !again {
			return err
		}
		if attempt+1 >= r.Policy.MaxAttempts {
			r.record(ctx, operation, "exhausted")
			return err
		}
		delay := r.Policy.Delay(attempt, rand.Float64()) // #nosec G404 -- scheduling jitter, not security.
		if after >= 0 {
			delay = after
		}
		r.record(ctx, operation, "retry")
		r.log.WarnContext(ctx, "retrying outgoing operation", "operation", operation, "attempt", attempt+2, "delay", delay, "error", err)
		if err := Wait(ctx, delay); err != nil {
			return err
		}
	}
}

func Wait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
