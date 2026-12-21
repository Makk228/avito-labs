package retry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }
func policy() Policy {
	return Policy{MaxAttempts: 4, Initial: time.Second, Max: 4 * time.Second, Multiplier: 2, Jitter: 0.2}
}

func TestDelay(t *testing.T) {
	p := policy()
	for n, base := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second} {
		require.Equal(t, base, p.Delay(n, 0.5))
		for _, random := range []float64{0, 0.1, 0.9, 0.999999} {
			d := p.Delay(n, random)
			require.GreaterOrEqual(t, d, time.Duration(float64(base)*0.8))
			require.LessOrEqual(t, d, min(p.Max, time.Duration(float64(base)*1.2)))
		}
	}
	require.Equal(t, p.Max, p.Delay(10000, 0.5))
}

func runner(t *testing.T) *Retry {
	t.Helper()
	r, err := New(policy(), noop.NewMeterProvider().Meter("test"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	return r
}

func TestRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runner(t)
		transient := errors.New("unavailable")
		attempts := 0
		start := time.Now()
		err := r.Do(context.Background(), "test", func(context.Context) error {
			attempts++
			if attempts < 3 {
				return transient
			}
			return nil
		}, func(error) (bool, time.Duration) { return true, -1 })
		require.NoError(t, err)
		require.Equal(t, 3, attempts)
		require.GreaterOrEqual(t, time.Since(start), 2400*time.Millisecond)
		require.LessOrEqual(t, time.Since(start), 3600*time.Millisecond)
	})
}

func TestRetryAfterAndExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runner(t)
		sentinel := errors.New("429")
		attempts := 0
		start := time.Now()
		err := r.Do(context.Background(), "test", func(context.Context) error { attempts++; return sentinel }, func(error) (bool, time.Duration) { return true, 10 * time.Second })
		require.ErrorIs(t, err, sentinel)
		require.Equal(t, 4, attempts)
		require.Equal(t, 30*time.Second, time.Since(start))
	})
}

func TestCancellationAndPermanentErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := runner(t)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		attempts := 0
		err := r.Do(ctx, "test", func(context.Context) error { attempts++; return errors.New("503") }, func(error) (bool, time.Duration) { return true, -1 })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, attempts)
		permanent := errors.New("400")
		attempts = 0
		err = r.Do(context.Background(), "test", func(context.Context) error { attempts++; return permanent }, func(error) (bool, time.Duration) { return false, -1 })
		require.ErrorIs(t, err, permanent)
		require.Equal(t, 1, attempts)
	})
}
