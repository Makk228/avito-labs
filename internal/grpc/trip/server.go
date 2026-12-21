package tripgrpc

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
	"github.com/Makk228/avito-labs/internal/grpc/trip/addposition"
	"github.com/Makk228/avito-labs/internal/grpc/trip/convert"
	"github.com/Makk228/avito-labs/internal/grpc/trip/create"
	"github.com/Makk228/avito-labs/internal/grpc/trip/finish"
	"github.com/Makk228/avito-labs/internal/grpc/trip/get"
	"github.com/Makk228/avito-labs/internal/grpc/trip/listpositions"
	"github.com/Makk228/avito-labs/internal/model"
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

func (s *Server) CreateTrip(ctx context.Context, in *pb.CreateTripRequest) (*pb.Trip, error) {
	return (&create.Handler{Usecase: s.Create}).CreateTrip(ctx, in)
}

func (s *Server) GetTrip(ctx context.Context, in *pb.GetTripRequest) (*pb.Trip, error) {
	return (&get.Handler{Usecase: s.Get}).GetTrip(ctx, in)
}

func (s *Server) FinishTrip(ctx context.Context, in *pb.FinishTripRequest) (*pb.Trip, error) {
	return (&finish.Handler{Usecase: s.Finish}).FinishTrip(ctx, in)
}

func (s *Server) AddPosition(ctx context.Context, in *pb.AddPositionRequest) (*pb.Position, error) {
	return (&addposition.Handler{Usecase: s.Save}).AddPosition(ctx, in)
}

func (s *Server) ListPositions(ctx context.Context, in *pb.ListPositionsRequest) (*pb.ListPositionsResponse, error) {
	return (&listpositions.Handler{Usecase: s.List}).ListPositions(ctx, in)
}
func MapError(err error) error   { return convert.MapError(err) }
func Trip(t model.Trip) *pb.Trip { return convert.Trip(t) }
func Interceptor(log *slog.Logger, meter metric.Meter) (grpc.UnaryServerInterceptor, error) {
	duration, err := meter.Float64Histogram("rpc.server.duration", metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (out any, err error) {
		start := time.Now()
		defer func() {
			if p := recover(); p != nil {
				log.ErrorContext(ctx, "grpc panic", "panic", p)
				err = status.Error(codes.Internal, "internal error")
			}
			code := status.Code(err)
			duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attribute.String("rpc.method", info.FullMethod), attribute.Int("rpc.grpc.status_code", int(code))))
			log.InfoContext(ctx, "grpc request", "method", info.FullMethod, "code", code.String())
		}()
		return next(ctx, req)
	}, nil
}
