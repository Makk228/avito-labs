package get

import (
	"context"

	"github.com/google/uuid"

	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
	"github.com/Makk228/avito-labs/internal/grpc/trip/convert"
	"github.com/Makk228/avito-labs/internal/model"
)

type Usecase interface {
	Get(context.Context, uuid.UUID) (model.Trip, error)
}

type Handler struct{ Usecase Usecase }

func (s *Handler) GetTrip(ctx context.Context, in *pb.GetTripRequest) (*pb.Trip, error) {
	id, e := convert.ParseID(in.GetTripId())
	if e != nil {
		return nil, e
	}
	t, e := s.Usecase.Get(ctx, id)
	if e != nil {
		return nil, convert.MapError(e)
	}
	return convert.Trip(t), nil
}
