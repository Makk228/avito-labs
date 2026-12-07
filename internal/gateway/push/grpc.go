package push

import (
	"context"
	pb "github.com/Makk228/avito-labs/internal/generated/push/v1"
	"github.com/Makk228/avito-labs/internal/model"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"time"
)

type GRPCGateway struct {
	conn    *grpc.ClientConn
	client  pb.PushServiceClient
	timeout time.Duration
}

func NewGRPC(addr string, timeout time.Duration) (*GRPCGateway, error) {
	c, e := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if e != nil {
		return nil, e
	}
	return &GRPCGateway{c, pb.NewPushServiceClient(c), timeout}, nil
}
func (g *GRPCGateway) RequestPosition(ctx context.Context, t model.StaleTrip) error {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	_, err := g.client.SendPush(ctx, &pb.SendPushRequest{RequestId: uuid.NewString(), RecipientId: t.DriverID.String(), Kind: pb.PushKind_PUSH_KIND_REQUEST_POSITION, Data: map[string]string{"trip_id": t.ID.String()}})
	return err
}
func (g *GRPCGateway) Close() { _ = g.conn.Close() }
