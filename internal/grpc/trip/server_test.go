package tripgrpc

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	d "github.com/Makk228/avito-labs/internal/domain/trip"
	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
	"github.com/Makk228/avito-labs/internal/model"
)

const invalidMessage = "invalid"

func TestErrorMapping(t *testing.T) {
	for _, c := range []struct {
		err  error
		code codes.Code
	}{{nil, codes.OK}, {&d.ValidationError{Field: "price", Message: invalidMessage}, codes.InvalidArgument}, {d.ErrTripNotFound, codes.NotFound}, {d.ErrTripCompleted, codes.FailedPrecondition}, {d.ErrDriverBusy, codes.AlreadyExists}, {errors.New("secret database"), codes.Internal}, {context.Canceled, codes.Canceled}, {context.DeadlineExceeded, codes.DeadlineExceeded}} {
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

type fakeUsecases struct{ err error }

func (f fakeUsecases) Create(context.Context, model.NewTrip, *uuid.UUID) (model.CreateTripResult, error) {
	return model.CreateTripResult{Trip: model.Trip{ID: testID}}, f.err
}

func (f fakeUsecases) Get(context.Context, uuid.UUID) (model.Trip, error) {
	return model.Trip{ID: testID}, f.err
}

func (f fakeUsecases) Finish(context.Context, uuid.UUID) (model.Trip, error) {
	return model.Trip{ID: testID}, f.err
}

func (f fakeUsecases) Save(context.Context, model.NewPosition) (model.Position, error) {
	return model.Position{ID: 1, TripID: testID}, f.err
}

func (f fakeUsecases) List(context.Context, uuid.UUID) ([]model.Position, error) {
	return []model.Position{{ID: 1, TripID: testID}}, f.err
}

var testID = uuid.MustParse("ed63eb83-981c-4180-bc9f-b1dbff4fc00c")

func TestAllMethodsSuccessAndErrors(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		err  error
		code codes.Code
	}{{"ok", nil, codes.OK}, {invalidMessage, &d.ValidationError{Message: invalidMessage}, codes.InvalidArgument}, {"missing", d.ErrTripNotFound, codes.NotFound}, {"completed", d.ErrTripCompleted, codes.FailedPrecondition}, {"busy", d.ErrDriverBusy, codes.AlreadyExists}, {"internal", errors.New("private"), codes.Internal}} {
		t.Run(tc.name, func(t *testing.T) {
			f := fakeUsecases{tc.err}
			s := &Server{Create: f, Get: f, Finish: f, Save: f, List: f}
			for name, call := range map[string]func() error{
				"create": func() error {
					out, e := s.CreateTrip(ctx, &pb.CreateTripRequest{UserId: testID.String(), DriverId: testID.String(), StartPoint: &pb.Coordinates{}, EndPoint: &pb.Coordinates{}, Price: 1})
					if e == nil && out.Id != testID.String() {
						t.Fatal("wrong trip")
					}
					return e
				},
				"get":    func() error { _, e := s.GetTrip(ctx, &pb.GetTripRequest{TripId: testID.String()}); return e },
				"finish": func() error { _, e := s.FinishTrip(ctx, &pb.FinishTripRequest{TripId: testID.String()}); return e },
				"save": func() error {
					_, e := s.AddPosition(ctx, &pb.AddPositionRequest{TripId: testID.String(), Coordinates: &pb.Coordinates{}, RecordedAt: timestamppb.Now()})
					return e
				},
				"list": func() error {
					_, e := s.ListPositions(ctx, &pb.ListPositionsRequest{TripId: testID.String()})
					return e
				},
			} {
				t.Run(name, func(t *testing.T) {
					if got := status.Code(call()); got != tc.code {
						t.Fatalf("got %v want %v", got, tc.code)
					}
				})
			}
		})
	}
}

func TestNilRequests(t *testing.T) {
	s := &Server{}
	ctx := context.Background()
	calls := []func() error{func() error { _, e := s.CreateTrip(ctx, nil); return e }, func() error { _, e := s.GetTrip(ctx, nil); return e }, func() error { _, e := s.FinishTrip(ctx, nil); return e }, func() error { _, e := s.AddPosition(ctx, nil); return e }, func() error { _, e := s.ListPositions(ctx, nil); return e }}
	for _, call := range calls {
		if status.Code(call()) != codes.InvalidArgument {
			t.Fatal("nil request accepted")
		}
	}
}
