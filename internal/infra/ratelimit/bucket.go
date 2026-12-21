// Package ratelimit implements a shared token bucket with immediate rejection.
package ratelimit

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type Bucket struct {
	mu                    sync.Mutex
	rps, capacity, tokens float64
	last                  time.Time
	now                   func() time.Time
	count                 metric.Int64Counter
}

func New(rps float64, burst int, now func() time.Time, meter metric.Meter) (*Bucket, error) {
	if rps <= 0 || math.IsNaN(rps) || math.IsInf(rps, 0) || burst < 1 {
		return nil, fmt.Errorf("invalid token bucket configuration")
	}
	count, err := meter.Int64Counter("tripgo.ratelimit.decisions")
	if err != nil {
		return nil, err
	}
	return &Bucket{rps: rps, capacity: float64(burst), tokens: float64(burst), last: now(), now: now, count: count}, nil
}

func (b *Bucket) Allow(ctx context.Context, operation string) bool {
	if ctx.Err() != nil {
		return false
	}
	b.mu.Lock()
	now := b.now()
	if now.After(b.last) {
		b.tokens = math.Min(b.capacity, b.tokens+now.Sub(b.last).Seconds()*b.rps)
		b.last = now
	}
	allowed := b.tokens >= 1
	if allowed {
		b.tokens--
	}
	b.mu.Unlock()
	result := "throttled"
	if allowed {
		result = "allowed"
	}
	b.count.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("result", result)))
	return allowed
}
