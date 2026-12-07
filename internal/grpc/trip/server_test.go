package tripgrpc

import (
	"context"
	"errors"
	"fmt"
	d "github.com/Makk228/avito-labs/internal/domain/trip"
	"github.com/Makk228/avito-labs/internal/model"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"testing"
	"time"
)

func TestErrorMapping(t *testing.T) {
	for _, c := range []struct {
		err  error
		code codes.Code
	}{{nil, codes.OK}, {&d.ValidationError{Field: "price", Message: "invalid"}, codes.InvalidArgument}, {d.ErrTripNotFound, codes.NotFound}, {d.ErrTripCompleted, codes.FailedPrecondition}, {d.ErrDriverBusy, codes.AlreadyExists}, {errors.New("secret database"), codes.Internal}, {context.Canceled, codes.Canceled}, {context.DeadlineExceeded, codes.DeadlineExceeded}} {
		e := c.err
		if e != nil {
			e = fmt.Errorf("wrapped: %w", e)
		}
		if got := status.Code(MapError(e)); got != c.code {
			t.Fatalf("%v: got %v want %v", e, got, c.code)
		}
	}
	if status.Convert(MapError(errors.New("secret"))).Message() == "secret" {
		t.Fatal("internal details exposed")
	}
}
func TestOptionalTimes(t *testing.T) {
	p := Trip(model.Trip{})
	if p.StartedAt != nil || p.FinishedAt != nil || p.LastPositionAt != nil {
		t.Fatal("zero times must be absent")
	}
	now := time.Now().UTC()
	p = Trip(model.Trip{StartedAt: now, FinishedAt: &now})
	if !p.StartedAt.AsTime().Equal(now) || !p.FinishedAt.AsTime().Equal(now) {
		t.Fatal("timestamp changed")
	}
}
