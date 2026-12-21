package outbox

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/goleak"
	"go.uber.org/mock/gomock"

	"github.com/Makk228/avito-labs/internal/domain/event"
	"github.com/Makk228/avito-labs/internal/infra/retry"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m, goleak.IgnoreCurrent()) }
func testConfig() Config {
	return Config{PollInterval: time.Second, PublishTimeout: 2 * time.Second, BatchSize: 10, Topic: "events", Backoff: retry.Policy{MaxAttempts: 3, Initial: time.Second, Max: time.Minute, Multiplier: 2, Jitter: 0.2}}
}
func testLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
func TestRunStopsOnCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		repo := NewMockrepository(ctrl)
		tx := NewMocktransactions(ctrl)
		pub := NewMockpublisher(ctrl)
		tx.EXPECT().Do(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).Times(1)
		repo.EXPECT().Claim(gomock.Any(), 10).Return([]event.Record{}, nil)
		repo.EXPECT().Stats(gomock.Any()).Return(int64(0), float64(0), nil)
		w, err := New(repo, tx, pub, testConfig(), noop.NewMeterProvider().Meter("test"), testLog())
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); w.Run(ctx) }()
		synctest.Wait()
		cancel()
		<-done
	})
}
