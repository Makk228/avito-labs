package convert

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	d "github.com/Makk228/avito-labs/internal/domain/trip"
	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
	"github.com/Makk228/avito-labs/internal/model"
)

func MapError(err error) error {
	if err == nil {
		return nil
	}
	var v *d.ValidationError
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.As(err, &v):
		return status.Error(codes.InvalidArgument, v.Error())
	case errors.Is(err, d.ErrTripNotFound):
		return status.Error(codes.NotFound, "trip not found")
	case errors.Is(err, d.ErrTripCompleted):
		return status.Error(codes.FailedPrecondition, "trip completed")
	case errors.Is(err, d.ErrDriverBusy):
		return status.Error(codes.AlreadyExists, "driver busy")
	}
	return status.Error(codes.Internal, "internal error")
}

func ParseID(s string) (uuid.UUID, error) {
	id, e := uuid.Parse(s)
	if e != nil || id == uuid.Nil {
		return uuid.Nil, status.Error(codes.InvalidArgument, "invalid UUID")
	}
	return id, nil
}

func Stamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func Optional(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return Stamp(*t)
}

func Point(p *pb.Coordinates) (model.Point, error) {
	if p == nil {
		return model.Point{}, status.Error(codes.InvalidArgument, "coordinates required")
	}
	return model.Point{Latitude: p.Latitude, Longitude: p.Longitude}, nil
}

func Trip(t model.Trip) *pb.Trip {
	s := pb.TripStatus_TRIP_STATUS_UNSPECIFIED
	if t.Status == d.StatusActive {
		s = pb.TripStatus_TRIP_STATUS_ACTIVE
	}
	if t.Status == d.StatusCompleted {
		s = pb.TripStatus_TRIP_STATUS_COMPLETED
	}
	return &pb.Trip{Id: t.ID.String(), UserId: t.UserID.String(), DriverId: t.DriverID.String(), StartPoint: &pb.Coordinates{Latitude: t.Start.Latitude, Longitude: t.Start.Longitude}, EndPoint: &pb.Coordinates{Latitude: t.End.Latitude, Longitude: t.End.Longitude}, Price: t.Price, Status: s, StartedAt: Stamp(t.StartedAt), FinishedAt: Optional(t.FinishedAt), LastPositionAt: Optional(t.LastPositionAt)}
}

func Position(p model.Position) *pb.Position {
	return &pb.Position{Id: p.ID, TripId: p.TripID.String(), Coordinates: &pb.Coordinates{Latitude: p.Coordinates.Latitude, Longitude: p.Coordinates.Longitude}, RecordedAt: Stamp(p.RecordedAt)}
}
