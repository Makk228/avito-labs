package push

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Makk228/avito-labs/internal/infra/ratelimit"
	"github.com/Makk228/avito-labs/internal/infra/retry"
	"github.com/Makk228/avito-labs/internal/model"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		err   error
		again bool
	}{
		{&HTTPError{StatusCode: 400}, false},
		{&HTTPError{StatusCode: 401}, false},
		{&HTTPError{StatusCode: 429}, true},
		{&HTTPError{StatusCode: 503}, true},
		{status.Error(codes.Unavailable, "down"), true},
		{status.Error(codes.DeadlineExceeded, "late"), true},
		{status.Error(codes.ResourceExhausted, "busy"), true},
		{status.Error(codes.InvalidArgument, "bad"), false},
		{context.Canceled, false},
		{context.DeadlineExceeded, true},
		{errors.New("unknown"), false},
	} {
		again, _ := retryable(tc.err)
		require.Equal(t, tc.again, again, tc.err.Error())
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.Equal(t, 3*time.Second, retryAfter("3", now))
	require.Equal(t, 5*time.Second, retryAfter(now.Add(5*time.Second).Format(http.TimeFormat), now))
	require.Equal(t, time.Duration(0), retryAfter(now.Add(-time.Hour).Format(http.TimeFormat), now))
	require.Equal(t, time.Duration(-1), retryAfter("broken", now))
}

func TestTaskBudgetAndStableID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		meter := noop.NewMeterProvider().Meter("test")
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		retries, err := retry.New(retry.Policy{MaxAttempts: 10, Initial: time.Second, Max: time.Second, Multiplier: 2, Jitter: 0.2}, meter, log)
		require.NoError(t, err)
		bucket, err := ratelimit.New(20, 40, time.Now, meter)
		require.NoError(t, err)
		base := NewMockPositionGateway(gomock.NewController(t))
		ids := []string{}
		base.EXPECT().RequestPosition(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, _ model.StaleTrip) error {
			ids = append(ids, ctx.Value(requestIDKey{}).(string))
			attempt, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			<-attempt.Done()
			return attempt.Err()
		}).Times(2)
		gateway := &Resilient{Base: base, Retry: retries, Limiter: bucket, Budget: 2500 * time.Millisecond, Log: log}
		start := time.Now()
		err = gateway.RequestPosition(context.Background(), model.StaleTrip{})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 2500*time.Millisecond, time.Since(start))
		require.Len(t, ids, 2)
		require.Equal(t, ids[0], ids[1])
	})
}

func TestLimiterRejectsWithoutCallingPush(t *testing.T) {
	meter := noop.NewMeterProvider().Meter("test")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	retries, err := retry.New(retry.Policy{MaxAttempts: 3, Initial: time.Second, Max: time.Second, Multiplier: 2, Jitter: 0.2}, meter, log)
	require.NoError(t, err)
	bucket, err := ratelimit.New(1, 1, func() time.Time { return time.Unix(100, 0) }, meter)
	require.NoError(t, err)
	base := NewMockPositionGateway(gomock.NewController(t))
	base.EXPECT().RequestPosition(gomock.Any(), gomock.Any()).Return(nil).Times(1)
	gateway := &Resilient{Base: base, Retry: retries, Limiter: bucket, Budget: time.Second, Log: log}
	require.NoError(t, gateway.RequestPosition(context.Background(), model.StaleTrip{}))
	require.ErrorIs(t, gateway.RequestPosition(context.Background(), model.StaleTrip{}), ErrRateLimited)
}

func TestHTTPRetryAfterIsHonored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockclient(ctrl)
		ids := NewMockidGenerator(ctrl)
		// The decorator supplies one stable request_id; the raw gateway must not generate another.
		client.EXPECT().Do(gomock.Any()).Return(&http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"2"}}, Body: io.NopCloser(strings.NewReader(""))}, nil)
		client.EXPECT().Do(gomock.Any()).Return(&http.Response{StatusCode: 202, Body: io.NopCloser(strings.NewReader("{}"))}, nil)
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		meter := noop.NewMeterProvider().Meter("test")
		retries, err := retry.New(retry.Policy{MaxAttempts: 3, Initial: time.Millisecond, Max: time.Second, Multiplier: 2, Jitter: 0.2}, meter, log)
		require.NoError(t, err)
		bucket, err := ratelimit.New(20, 40, time.Now, meter)
		require.NoError(t, err)
		g := &Resilient{Base: &Gateway{client: client, ids: ids, endpoint: "http://test/api/v1/push"}, Retry: retries, Limiter: bucket, Budget: 3 * time.Second, Log: log}
		start := time.Now()
		require.NoError(t, g.RequestPosition(context.Background(), model.StaleTrip{}))
		require.Equal(t, 2*time.Second, time.Since(start))
	})
}
