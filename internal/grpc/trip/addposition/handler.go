package addposition

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
	"github.com/Makk228/avito-labs/internal/grpc/trip/convert"
	"github.com/Makk228/avito-labs/internal/model"
)

type Usecase interface {
	Save(context.Context, model.NewPosition) (model.Position, error)
}

type Handler struct{ Usecase Usecase }

func (s *Handler) AddPosition(ctx context.Context, in *pb.AddPositionRequest) (*pb.Position, error) {
	id, e := convert.ParseID(in.GetTripId())
	if e != nil {
		return nil, e
	}
	p, e := convert.Point(in.GetCoordinates())
	if e != nil {
		return nil, e
	}
	if in.RecordedAt == nil || in.RecordedAt.CheckValid() != nil {
		return nil, status.Error(codes.InvalidArgument, "recorded_at required")
	}
	v, e := s.Usecase.Save(ctx, model.NewPosition{TripID: id, Coordinates: p, RecordedAt: in.RecordedAt.AsTime()})
	if e != nil {
		return nil, convert.MapError(e)
	}
	return convert.Position(v), nil
}
