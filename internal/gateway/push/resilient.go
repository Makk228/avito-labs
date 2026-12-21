//go:generate go run go.uber.org/mock/mockgen -source resilient.go -destination resilient_mocks_test.go -package push
package push

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Makk228/avito-labs/internal/infra/ratelimit"
	"github.com/Makk228/avito-labs/internal/infra/retry"
	"github.com/Makk228/avito-labs/internal/model"
)

type PositionGateway interface {
	RequestPosition(context.Context, model.StaleTrip) error
	Close()
}

type Resilient struct {
	Base    PositionGateway
	Retry   *retry.Retry
	Limiter *ratelimit.Bucket
	Budget  time.Duration
	Log     *slog.Logger
}

type requestIDKey struct{}

func requestID(ctx context.Context, generate func() uuid.UUID) string {
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		return id
	}
	return generate().String()
}

var ErrRateLimited = errors.New("push rate limit exceeded")

func (g *Resilient) RequestPosition(ctx context.Context, trip model.StaleTrip) error {
	ctx, cancel := context.WithTimeout(ctx, g.Budget)
	defer cancel()
	ctx = context.WithValue(ctx, requestIDKey{}, uuid.NewString())
	return g.Retry.Do(ctx, "push", func(ctx context.Context) error {
		if !g.Limiter.Allow(ctx, "push") {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			g.Log.WarnContext(ctx, "push rate limit exceeded")
			return ErrRateLimited
		}
		return g.Base.RequestPosition(ctx, trip)
	}, retryable)
}

func (g *Resilient) Close() { g.Base.Close() }

func retryable(err error) (bool, time.Duration) {
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrRateLimited) {
		return false, -1
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.StatusCode == http.StatusTooManyRequests {
			return true, retryAfter(httpErr.RetryAfter, time.Now())
		}
		return httpErr.StatusCode >= 500 && httpErr.StatusCode <= 599, -1
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted:
		return true, -1
	}
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()), -1
}

func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(0, at.Sub(now))
	}
	return -1
}
