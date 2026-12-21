package push

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	pb "github.com/Makk228/avito-labs/internal/generated/push/v1"
	"github.com/Makk228/avito-labs/internal/model"
)

type GRPCGateway struct {
	conn    *grpc.ClientConn
	client  pb.PushServiceClient
	timeout time.Duration
}

func NewGRPC(addr string, timeout time.Duration, log *slog.Logger, tp trace.TracerProvider, mp metric.MeterProvider) (*GRPCGateway, error) {
	duration, e := mp.Meter("push").Float64Histogram("rpc.client.duration", metric.WithUnit("s"))
	if e != nil {
		return nil, e
	}
	interceptor := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		start := time.Now()
		err := invoke(ctx, method, req, reply, cc, opts...)
		code := status.Code(err)
		duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attribute.String("rpc.method", method), attribute.Int("rpc.grpc.status_code", int(code))))
		if err != nil {
			log.WarnContext(ctx, "push grpc failed", "code", code.String(), "error", err)
		}
		return err
	}
	c, e := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithUnaryInterceptor(interceptor), grpc.WithStatsHandler(otelgrpc.NewClientHandler(otelgrpc.WithTracerProvider(tp), otelgrpc.WithMeterProvider(mp), otelgrpc.WithPropagators(propagation.TraceContext{}))))
	if e != nil {
		return nil, e
	}
	return &GRPCGateway{c, pb.NewPushServiceClient(c), timeout}, nil
}

func (g *GRPCGateway) RequestPosition(ctx context.Context, t model.StaleTrip) error {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	_, err := g.client.SendPush(ctx, &pb.SendPushRequest{RequestId: requestID(ctx, uuid.New), RecipientId: t.DriverID.String(), Kind: pb.PushKind_PUSH_KIND_REQUEST_POSITION, Data: map[string]string{"trip_id": t.ID.String()}})
	return err
}
func (g *GRPCGateway) Close() { _ = g.conn.Close() }
