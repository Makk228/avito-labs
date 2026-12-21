package push

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/Makk228/avito-labs/internal/generated/push/v1"
	"github.com/Makk228/avito-labs/internal/model"
)

type pushServer struct {
	pb.UnimplementedPushServiceServer
	code     codes.Code
	requests chan *pb.SendPushRequest
}

func (s *pushServer) SendPush(ctx context.Context, in *pb.SendPushRequest) (*pb.SendPushResponse, error) {
	s.requests <- in
	if s.code == codes.DeadlineExceeded {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if s.code != codes.OK {
		return nil, status.Error(s.code, "simulated")
	}
	return &pb.SendPushResponse{MessageId: "accepted"}, nil
}

func TestGRPCGateway(t *testing.T) {
	for _, code := range []codes.Code{codes.OK, codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted} {
		t.Run(code.String(), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server := grpc.NewServer()
			handler := &pushServer{code: code, requests: make(chan *pb.SendPushRequest, 2)}
			pb.RegisterPushServiceServer(server, handler)
			done := make(chan error, 1)
			go func() { done <- server.Serve(listener) }()
			defer func() { server.Stop(); require.NoError(t, <-done) }()
			gateway, err := NewGRPC(listener.Addr().String(), 300*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)), tracenoop.NewTracerProvider(), noop.NewMeterProvider())
			require.NoError(t, err)
			defer gateway.Close()
			trip := model.StaleTrip{ID: uuid.New(), DriverID: uuid.New()}
			err = gateway.RequestPosition(context.Background(), trip)
			require.Equal(t, code, status.Code(err))
			request := <-handler.requests
			require.Equal(t, trip.DriverID.String(), request.RecipientId)
			require.Equal(t, trip.ID.String(), request.Data["trip_id"])
			require.Equal(t, pb.PushKind_PUSH_KIND_REQUEST_POSITION, request.Kind)
			_, err = uuid.Parse(request.RequestId)
			require.NoError(t, err)
		})
	}
}
