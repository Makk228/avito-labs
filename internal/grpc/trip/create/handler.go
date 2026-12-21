package create

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
	"github.com/Makk228/avito-labs/internal/grpc/trip/convert"
	"github.com/Makk228/avito-labs/internal/model"
)

type Usecase interface {
	Create(context.Context, model.NewTrip, *uuid.UUID) (model.CreateTripResult, error)
}

type Handler struct{ Usecase Usecase }

func (s *Handler) CreateTrip(ctx context.Context, in *pb.CreateTripRequest) (*pb.Trip, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "request required")
	}
	u, e := convert.ParseID(in.UserId)
	if e != nil {
		return nil, e
	}
	d, e := convert.ParseID(in.DriverId)
	if e != nil {
		return nil, e
	}
	a, e := convert.Point(in.StartPoint)
	if e != nil {
		return nil, e
	}
	b, e := convert.Point(in.EndPoint)
	if e != nil {
		return nil, e
	}
	t, e := s.Usecase.Create(ctx, model.NewTrip{UserID: u, DriverID: d, Start: a, End: b, Price: in.Price}, nil)
	if e != nil {
		return nil, convert.MapError(e)
	}
	return convert.Trip(t.Trip), nil
}
