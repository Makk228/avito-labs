//go:build integration

package container_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	pgcontainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Makk228/avito-labs/internal/config"
	"github.com/Makk228/avito-labs/internal/container"
	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
)

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	return addr
}

func TestLab5HTTPGRPCAndBrokerOutage(t *testing.T) {
	const kafkaContainer = "codex-lab5-kafka-check"
	dbURL, brokerAddr := os.Getenv("LAB5_TEST_DATABASE_URL"), os.Getenv("LAB5_TEST_BROKERS")
	if brokerAddr == "" || os.Getenv("LAB5_TEST_KAFKA_CONTAINER") != kafkaContainer {
		t.Skip("requires isolated lab5 test environment")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	if dbURL == "" {
		database, err := pgcontainer.Run(ctx, "postgres:17-alpine", pgcontainer.WithDatabase("lab5"), pgcontainer.WithUsername("lab5"), pgcontainer.WithPassword("lab5"), pgcontainer.BasicWaitStrategies())
		require.NoError(t, err)
		testcontainers.CleanupContainer(t, database)
		dbURL, err = database.ConnectionString(ctx, "sslmode=disable")
		require.NoError(t, err)
	}
	data, err := os.ReadFile("../../.env.example")
	require.NoError(t, err)
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			t.Setenv(key, value)
		}
	}
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()
	httpAddr, grpcAddr := freeAddress(t), freeAddress(t)
	t.Setenv("DATABASE_URL", dbURL)
	t.Setenv("BROKER_BROKERS", brokerAddr)
	t.Setenv("HTTP_ADDR", httpAddr)
	t.Setenv("GRPC_ADDR", grpcAddr)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("POSITION_CHECK_INTERVAL", "1h")
	t.Setenv("CONSUMER_GROUP", "http-grpc-"+uuid.NewString())
	t.Setenv("SHUTDOWN_TIMEOUT", "5s")
	cfg, err := config.Load()
	require.NoError(t, err)
	app, err := container.New(ctx, cfg)
	require.NoError(t, err)
	require.NoError(t, app.Migrate(ctx, "up"))
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- app.Run(runCtx) }()
	stopped := false
	defer func() {
		if stopped {
			return
		}
		stop()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(8 * time.Second):
			t.Error("shutdown timed out")
		}
	}()
	conn, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	client := pb.NewTripServiceClient(conn)
	trip, err := client.CreateTrip(ctx, &pb.CreateTripRequest{UserId: uuid.NewString(), DriverId: uuid.NewString(), StartPoint: &pb.Coordinates{Latitude: 1, Longitude: 2}, EndPoint: &pb.Coordinates{Latitude: 3, Longitude: 4}, Price: 1500}, grpc.WaitForReady(true))
	require.NoError(t, err)
	httpClient := &http.Client{Timeout: 8 * time.Second}
	checkHTTP := func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+httpAddr+"/api/v1/trips/"+trip.Id, nil)
		require.NoError(t, err)
		res, err := httpClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)
		var payload map[string]any
		require.NoError(t, json.NewDecoder(res.Body).Decode(&payload))
		require.Equal(t, trip.Id, payload["id"])
		require.Equal(t, float64(trip.Price), payload["price"])
	}
	checkHTTP()
	got, err := client.GetTrip(ctx, &pb.GetTripRequest{TripId: trip.Id})
	require.NoError(t, err)
	require.Equal(t, trip.Id, got.Id)
	_, err = client.AddPosition(ctx, &pb.AddPositionRequest{TripId: trip.Id, Coordinates: &pb.Coordinates{Latitude: 1, Longitude: 2}, RecordedAt: timestamppb.Now()})
	require.NoError(t, err)
	route, err := client.ListPositions(ctx, &pb.ListPositionsRequest{TripId: trip.Id})
	require.NoError(t, err)
	require.Len(t, route.Positions, 1)
	require.NoError(t, exec.CommandContext(ctx, "docker", "pause", kafkaContainer).Run())
	defer func() { require.NoError(t, exec.Command("docker", "unpause", kafkaContainer).Run()) }()
	checkHTTP()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+httpAddr+"/api/v1/trips/"+trip.Id+"/finish", nil)
	require.NoError(t, err)
	response, err := httpClient.Do(req)
	require.NoError(t, err)
	_, readErr := io.Copy(io.Discard, response.Body)
	require.NoError(t, readErr)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)
	checkHTTP()
	pool, err := pgxpool.New(ctx, dbURL)
	require.NoError(t, err)
	defer pool.Close()
	var pending bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT published_at IS NULL FROM outbox_events WHERE aggregate_id=$1", trip.Id).Scan(&pending))
	require.True(t, pending)
	// Keep Kafka paused through shutdown: leaving the group must be bounded.
	stop()
	select {
	case err := <-done:
		stopped = true
		require.NoError(t, err)
	case <-time.After(7 * time.Second):
		t.Fatal("shutdown blocked on unavailable Kafka")
	}
}
