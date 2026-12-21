package ratelimit

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }
func TestRefillAndBurst(t *testing.T) {
	now := time.Unix(100, 0)
	bucket, err := New(10, 3, func() time.Time { return now }, noop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	for range 3 {
		require.True(t, bucket.Allow(context.Background(), "test"))
	}
	require.False(t, bucket.Allow(context.Background(), "test"))
	for range 10 {
		now = now.Add(100 * time.Millisecond)
		require.True(t, bucket.Allow(context.Background(), "test"))
		require.False(t, bucket.Allow(context.Background(), "test"))
	}
	now = now.Add(time.Hour)
	for range 3 {
		require.True(t, bucket.Allow(context.Background(), "test"))
	}
	require.False(t, bucket.Allow(context.Background(), "test"))
}

func TestConcurrentCallsAndCancellation(t *testing.T) {
	bucket, err := New(10, 40, func() time.Time { return time.Unix(100, 0) }, noop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range 1000 {
		wg.Go(func() {
			if bucket.Allow(context.Background(), "test") {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 40, allowed.Load())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.False(t, bucket.Allow(ctx, "test"))
}
