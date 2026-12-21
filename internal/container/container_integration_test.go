//go:build integration

package container_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	pgcontainer "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/Makk228/avito-labs/internal/config"
	"github.com/Makk228/avito-labs/internal/container"
)

func TestShutdownCollectsGaugeBeforeClosingDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pg, err := pgcontainer.Run(ctx, "postgres:17-alpine",
		pgcontainer.WithDatabase("tripgo"),
		pgcontainer.WithUsername("tripgo"),
		pgcontainer.WithPassword("tripgo"),
		pgcontainer.BasicWaitStrategies(),
	)
	require.NoError(t, err)
	testcontainers.CleanupContainer(t, pg)
	databaseURL, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	cfg := config.Config{
		Resilience:      config.Resilience{MaxAttempts: 3, Initial: time.Millisecond, Max: time.Second, Multiplier: 2, Jitter: 0.2, RPS: 20, Burst: 40, TaskTimeout: 3 * time.Second, PublishTimeout: 5 * time.Second},
		ShutdownTimeout: 5 * time.Second,
		HTTP: config.HTTP{
			Addr:              "127.0.0.1:0",
			ReadTimeout:       time.Second,
			ReadHeaderTimeout: time.Second,
			WriteTimeout:      time.Second,
			IdleTimeout:       time.Second,
		},
		DB: config.DB{
			URL:             databaseURL,
			MaxConns:        2,
			MinConns:        0,
			MaxConnLifetime: time.Minute,
			ConnectTimeout:  5 * time.Second,
			QueryTimeout:    time.Second,
		},
		Idempotency: config.Idempotency{
			KeyTTL:          time.Hour,
			CleanupInterval: time.Hour,
		},
		Positions: config.Positions{
			CheckInterval: time.Hour,
			StaleAfter:    time.Minute,
			Workers:       2,
			QueueSize:     10,
		},
		Push: config.Push{URL: collector.URL, RequestTimeout: time.Second},
		Telemetry: config.Telemetry{
			Endpoint: collector.URL,
			Protocol: "http/protobuf",
			Version:  "test",
		},
	}
	app, err := container.New(ctx, cfg)
	require.NoError(t, err)
	require.NoError(t, app.Migrate(ctx, "up"))

	// A canceled lifecycle context deterministically triggers graceful shutdown.
	// MeterProvider.Shutdown performs a final collection of the database gauge.
	runCtx, stop := context.WithCancel(ctx)
	stop()

	require.NoError(t, app.Run(runCtx))
}
