package listpositions

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
	"github.com/Makk228/avito-labs/internal/grpc/trip/convert"
	"github.com/Makk228/avito-labs/internal/model"
)

type Usecase interface {
	List(context.Context, uuid.UUID) ([]model.Position, error)
}

type Handler struct{ Usecase Usecase }

func (s *Handler) ListPositions(ctx context.Context, in *pb.ListPositionsRequest) (*pb.ListPositionsResponse, error) {
	id, e := convert.ParseID(in.GetTripId())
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
	vs, e := s.Usecase.List(ctx, id)
	if e != nil {
		return nil, convert.MapError(e)
	}
	out := &pb.ListPositionsResponse{}
	for _, p := range vs {
		if in.From != nil && p.RecordedAt.Before(in.From.AsTime()) {
			continue
		}
		if in.To != nil && p.RecordedAt.After(in.To.AsTime()) {
			continue
		}
		out.Positions = append(out.Positions, convert.Position(p))
		if in.Limit > 0 && len(out.Positions) >= int(in.Limit) {
			break
		}
	}
	return out, nil
}
