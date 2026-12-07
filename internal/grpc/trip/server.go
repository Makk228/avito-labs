package tripgrpc

import (
	"context"
	"errors"
	d "github.com/Makk228/avito-labs/internal/domain/trip"
	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
	"github.com/Makk228/avito-labs/internal/model"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"log/slog"
	"time"
)

type Creator interface {
	Create(context.Context, model.NewTrip, *uuid.UUID) (model.CreateTripResult, error)
}
type Getter interface {
	Get(context.Context, uuid.UUID) (model.Trip, error)
}
type Finisher interface {
	Finish(context.Context, uuid.UUID) (model.Trip, error)
}
type Saver interface {
	Save(context.Context, model.NewPosition) (model.Position, error)
}
type Lister interface {
	List(context.Context, uuid.UUID) ([]model.Position, error)
}
type Server struct {
	pb.UnimplementedTripServiceServer
	Create Creator
	Get    Getter
	Finish Finisher
	Save   Saver
	List   Lister
}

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
func parseID(s string) (uuid.UUID, error) {
	id, e := uuid.Parse(s)
	if e != nil || id == uuid.Nil {
		return uuid.Nil, status.Error(codes.InvalidArgument, "invalid UUID")
	}
	return id, nil
}
func stamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}
func optional(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return stamp(*t)
}
func point(p *pb.Coordinates) (model.Point, error) {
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
	return &pb.Trip{Id: t.ID.String(), UserId: t.UserID.String(), DriverId: t.DriverID.String(), StartPoint: &pb.Coordinates{Latitude: t.Start.Latitude, Longitude: t.Start.Longitude}, EndPoint: &pb.Coordinates{Latitude: t.End.Latitude, Longitude: t.End.Longitude}, Price: t.Price, Status: s, StartedAt: stamp(t.StartedAt), FinishedAt: optional(t.FinishedAt), LastPositionAt: optional(t.LastPositionAt)}
}
func Position(p model.Position) *pb.Position {
	return &pb.Position{Id: p.ID, TripId: p.TripID.String(), Coordinates: &pb.Coordinates{Latitude: p.Coordinates.Latitude, Longitude: p.Coordinates.Longitude}, RecordedAt: stamp(p.RecordedAt)}
}
func (s *Server) CreateTrip(ctx context.Context, in *pb.CreateTripRequest) (*pb.Trip, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	u, e := parseID(in.UserId)
	if e != nil {
		return nil, e
	}
	d, e := parseID(in.DriverId)
	if e != nil {
		return nil, e
	}
	a, e := point(in.StartPoint)
	if e != nil {
		return nil, e
	}
	b, e := point(in.EndPoint)
	if e != nil {
		return nil, e
	}
	t, e := s.Create.Create(ctx, model.NewTrip{UserID: u, DriverID: d, Start: a, End: b, Price: in.Price}, nil)
	if e != nil {
		return nil, MapError(e)
	}
	return Trip(t.Trip), nil
}
func (s *Server) GetTrip(ctx context.Context, in *pb.GetTripRequest) (*pb.Trip, error) {
	id, e := parseID(in.GetTripId())
	if e != nil {
		return nil, e
	}
	t, e := s.Get.Get(ctx, id)
	if e != nil {
		return nil, MapError(e)
	}
	return Trip(t), nil
}
func (s *Server) FinishTrip(ctx context.Context, in *pb.FinishTripRequest) (*pb.Trip, error) {
	id, e := parseID(in.GetTripId())
	if e != nil {
		return nil, e
	}
	t, e := s.Finish.Finish(ctx, id)
	if e != nil {
		return nil, MapError(e)
	}
	return Trip(t), nil
}
func (s *Server) AddPosition(ctx context.Context, in *pb.AddPositionRequest) (*pb.Position, error) {
	id, e := parseID(in.GetTripId())
	if e != nil {
		return nil, e
	}
	p, e := point(in.GetCoordinates())
	if e != nil {
		return nil, e
	}
	if in.RecordedAt == nil || in.RecordedAt.CheckValid() != nil {
		return nil, status.Error(codes.InvalidArgument, "recorded_at required")
	}
	v, e := s.Save.Save(ctx, model.NewPosition{TripID: id, Coordinates: p, RecordedAt: in.RecordedAt.AsTime()})
	if e != nil {
		return nil, MapError(e)
	}
	return Position(v), nil
}
func (s *Server) ListPositions(ctx context.Context, in *pb.ListPositionsRequest) (*pb.ListPositionsResponse, error) {
	id, e := parseID(in.GetTripId())
	if e != nil {
		return nil, e
	}
	if in.Limit < 0 {
		return nil, status.Error(codes.InvalidArgument, "negative limit")
	}
	for _, t := range []*timestamppb.Timestamp{in.From, in.To} {
		if t != nil && t.CheckValid() != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid time")
		}
	}
	if in.From != nil && in.To != nil && in.From.AsTime().After(in.To.AsTime()) {
		return nil, status.Error(codes.InvalidArgument, "invalid range")
	}
	vs, e := s.List.List(ctx, id)
	if e != nil {
		return nil, MapError(e)
	}
	out := &pb.ListPositionsResponse{}
	for _, p := range vs {
		if in.From != nil && p.RecordedAt.Before(in.From.AsTime()) {
			continue
		}
		if in.To != nil && p.RecordedAt.After(in.To.AsTime()) {
			continue
		}
		out.Positions = append(out.Positions, Position(p))
		if in.Limit > 0 && len(out.Positions) >= int(in.Limit) {
			break
		}
	}
	return out, nil
}
func Interceptor(log *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (out any, err error) {
		defer func() {
			if p := recover(); p != nil {
				log.ErrorContext(ctx, "grpc panic", "panic", p)
				err = status.Error(codes.Internal, "internal error")
			}
			log.InfoContext(ctx, "grpc request", "method", info.FullMethod, "code", status.Code(err).String())
		}()
		return next(ctx, req)
	}
}
