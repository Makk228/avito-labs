//go:build integration

package push

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/Makk228/avito-labs/internal/infra/ratelimit"
	"github.com/Makk228/avito-labs/internal/infra/retry"
	"github.com/Makk228/avito-labs/internal/model"
)

func TestOfficialPushFaultInjection(t *testing.T) {
	admin, addr := os.Getenv("LAB5_PUSH_ADMIN_URL"), os.Getenv("LAB5_PUSH_GRPC_ADDR")
	if admin == "" || addr == "" {
		t.Skip("set LAB5_PUSH_ADMIN_URL and LAB5_PUSH_GRPC_ADDR to an isolated official push stub")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	patch := func(payload string) {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, admin+"/admin/behaviour", bytes.NewBufferString(payload)) // #nosec G704 -- explicit isolated test endpoint supplied by the test operator.
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		response, err := (&http.Client{Timeout: time.Second}).Do(request) // #nosec G704 -- explicit isolated test endpoint supplied by the test operator.
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusOK, response.StatusCode)
	}
	patch(`{"fail_rate":0,"latency_ms":0}`)
	defer patch(`{"fail_rate":0,"latency_ms":0}`)
	for _, hardened := range []bool{false, true} {
		reader := metric.NewManualReader()
		mp := metric.NewMeterProvider(metric.WithReader(reader))
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		gateway, err := NewGRPC(addr, time.Second, log, noop.NewTracerProvider(), mp)
		require.NoError(t, err)
		var current PositionGateway = gateway
		if hardened {
			retries, err := retry.New(retry.Policy{MaxAttempts: 3, Initial: 100 * time.Millisecond, Max: 2 * time.Second, Multiplier: 2, Jitter: 0.2}, mp.Meter("test"), log)
			require.NoError(t, err)
			limiter, err := ratelimit.New(20, 40, time.Now, mp.Meter("test"))
			require.NoError(t, err)
			current = &Resilient{Base: gateway, Retry: retries, Limiter: limiter, Budget: 3 * time.Second, Log: log}
		}
		patch(`{"fail_rate":0.5,"latency_ms":2000}`)
		started := time.Now()
		var failures atomic.Int64
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				if current.RequestPosition(ctx, model.StaleTrip{ID: uuid.New(), DriverID: uuid.New()}) != nil {
					failures.Add(1)
				}
			})
		}
		wg.Wait()
		elapsed := time.Since(started)
		require.EqualValues(t, 4, failures.Load())
		require.Less(t, elapsed, 4*time.Second)
		var snapshot metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(ctx, &snapshot))
		counts := map[string]int64{}
		var rpcCalls uint64
		for _, scope := range snapshot.ScopeMetrics {
			for _, m := range scope.Metrics {
				switch data := m.Data.(type) {
				case metricdata.Sum[int64]:
					for _, point := range data.DataPoints {
						label, _ := point.Attributes.Value("outcome")
						if label.AsString() == "" {
							label, _ = point.Attributes.Value("result")
						}
						counts[m.Name+":"+label.AsString()] += point.Value
					}
				case metricdata.Histogram[float64]:
					if m.Name == "rpc.client.duration" {
						for _, point := range data.DataPoints {
							rpcCalls += point.Count
						}
					}
				}
			}
		}
		payload, err := json.Marshal(counts)
		require.NoError(t, err)
		t.Logf("hardened=%t tasks=4 failed=%d elapsed=%s rpc_calls=%d metrics=%s", hardened, failures.Load(), elapsed.Round(time.Millisecond), rpcCalls, payload)
		if hardened {
			require.Positive(t, counts["tripgo.retry.attempts:retry"])
			require.Positive(t, counts["tripgo.ratelimit.decisions:allowed"])
		}
		patch(`{"fail_rate":0,"latency_ms":0}`)
		require.NoError(t, current.RequestPosition(ctx, model.StaleTrip{ID: uuid.New(), DriverID: uuid.New()}))
		current.Close()
		require.NoError(t, mp.Shutdown(ctx))
	}
}
