// Package container is the application's composition root.
package container

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/Makk228/avito-labs/internal/config"
	"github.com/Makk228/avito-labs/internal/consumer/tripcommands"
	"github.com/Makk228/avito-labs/internal/gateway/push"
	pb "github.com/Makk228/avito-labs/internal/generated/trip/v1"
	tripgrpc "github.com/Makk228/avito-labs/internal/grpc/trip"
	transport "github.com/Makk228/avito-labs/internal/http"
	"github.com/Makk228/avito-labs/internal/http/middleware"
	listhandler "github.com/Makk228/avito-labs/internal/http/position/list"
	savehandler "github.com/Makk228/avito-labs/internal/http/position/save"
	createhandler "github.com/Makk228/avito-labs/internal/http/trip/create"
	finishhandler "github.com/Makk228/avito-labs/internal/http/trip/finish"
	gethandler "github.com/Makk228/avito-labs/internal/http/trip/get"
	broker "github.com/Makk228/avito-labs/internal/infra/kafka"
	"github.com/Makk228/avito-labs/internal/infra/postgres"
	"github.com/Makk228/avito-labs/internal/infra/postgres/transaction"
	"github.com/Makk228/avito-labs/internal/infra/ratelimit"
	"github.com/Makk228/avito-labs/internal/infra/retry"
	"github.com/Makk228/avito-labs/internal/infra/system"
	"github.com/Makk228/avito-labs/internal/infra/telemetry"
	"github.com/Makk228/avito-labs/internal/model"
	"github.com/Makk228/avito-labs/internal/repository/commands"
	"github.com/Makk228/avito-labs/internal/repository/idempotency"
	outboxrepo "github.com/Makk228/avito-labs/internal/repository/outbox"
	positionrepo "github.com/Makk228/avito-labs/internal/repository/position"
	triprepo "github.com/Makk228/avito-labs/internal/repository/trip"
	"github.com/Makk228/avito-labs/internal/usecase/position/list"
	"github.com/Makk228/avito-labs/internal/usecase/position/save"
	"github.com/Makk228/avito-labs/internal/usecase/trip/command"
	"github.com/Makk228/avito-labs/internal/usecase/trip/create"
	"github.com/Makk228/avito-labs/internal/usecase/trip/finish"
	"github.com/Makk228/avito-labs/internal/usecase/trip/get"
	"github.com/Makk228/avito-labs/internal/worker/keycleanup"
	outboxworker "github.com/Makk228/avito-labs/internal/worker/outbox"
	"github.com/Makk228/avito-labs/internal/worker/positions"
)

type Container struct {
	outbox    *outboxworker.Worker
	consumer  *tripcommands.Consumer
	cfg       config.Config
	log       *slog.Logger
	pool      *pgxpool.Pool
	telemetry *telemetry.Providers
	server    *http.Server
	cleanup   *keycleanup.Worker
	positions *positions.Worker
	push      interface {
		RequestPosition(context.Context, model.StaleTrip) error
		Close()
	}
	grpcServer *grpc.Server
	broker     *broker.Broker
}

func New(ctx context.Context, cfg config.Config) (*Container, error) {
	log := telemetry.NewLogger(os.Stdout, cfg.LogLevel)
	providers, err := telemetry.New(ctx, cfg.Telemetry, log)
	if err != nil {
		return nil, err
	}

	c := &Container{cfg: cfg, log: log, telemetry: providers}
	if err := c.build(ctx); err != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
		defer cancel()
		return nil, errors.Join(err, c.Close(closeCtx))
	}

	return c, nil
}

func (c *Container) build(ctx context.Context) error {
	meter := c.telemetry.Meters.Meter("trip-service")
	tracer, err := postgres.NewQueryTracer(c.telemetry.Traces, meter)
	if err != nil {
		return err
	}

	poolCfg, err := postgres.PoolConfig(c.cfg.DB, tracer)
	if err != nil {
		return err
	}

	c.pool, err = pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return fmt.Errorf("create database pool: %w", err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, c.cfg.DB.ConnectTimeout)
	defer cancel()
	if err := c.pool.Ping(pingCtx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}

	tx := transaction.NewTxManager(c.pool, c.cfg.DB.QueryTimeout)
	trips := triprepo.NewTripRepository(c.pool, c.cfg.DB.QueryTimeout)
	keys := idempotency.NewIdempotencyRepository(c.pool, c.cfg.DB.QueryTimeout)
	counters, err := telemetry.NewCounters(meter, trips)
	if err != nil {
		return err
	}

	runtime := system.Runtime{}
	positionMetrics, err := telemetry.NewPositionMetrics(meter)
	if err != nil {
		return err
	}

	if c.cfg.Push.GRPCAddr != "" {
		c.push, err = push.NewGRPC(c.cfg.Push.GRPCAddr, c.cfg.Push.RequestTimeout, c.log, c.telemetry.Traces, c.telemetry.Meters)
	} else {
		c.push, err = push.New(push.Dependencies{IDs: runtime, Traces: c.telemetry.Traces}, push.Config{
			URL:     c.cfg.Push.URL,
			Timeout: c.cfg.Push.RequestTimeout,
		})
	}
	if err != nil {
		return err
	}

	policy := retry.Policy{MaxAttempts: c.cfg.Resilience.MaxAttempts, Initial: c.cfg.Resilience.Initial, Max: c.cfg.Resilience.Max, Multiplier: c.cfg.Resilience.Multiplier, Jitter: c.cfg.Resilience.Jitter}
	retries, err := retry.New(policy, meter, c.log)
	if err != nil {
		return err
	}
	limiter, err := ratelimit.New(c.cfg.Resilience.RPS, c.cfg.Resilience.Burst, time.Now, meter)
	if err != nil {
		return err
	}
	c.push = &push.Resilient{Base: c.push, Retry: retries, Limiter: limiter, Budget: c.cfg.Resilience.TaskTimeout, Log: c.log}
	c.positions = positions.New(positions.Dependencies{
		Trips:   trips,
		Push:    c.push,
		Clock:   runtime,
		Ticker:  &system.Ticker{},
		Logger:  c.log,
		Metrics: positionMetrics,
		Tracer:  c.telemetry.Traces.Tracer("positions"),
	}, positions.Config{
		CheckInterval:   c.cfg.Positions.CheckInterval,
		StaleAfter:      c.cfg.Positions.StaleAfter,
		Workers:         c.cfg.Positions.Workers,
		QueueSize:       c.cfg.Positions.QueueSize,
		RequestTimeout:  c.cfg.Resilience.TaskTimeout,
		ShutdownTimeout: c.cfg.ShutdownTimeout,
	})
	points := positionrepo.New(c.pool, c.cfg.DB.QueryTimeout)
	saveUC := save.New(save.Dependencies{
		Transactions: tx,
		Trips:        trips,
		Positions:    points,
		Queue:        c.positions,
		Clock:        runtime,
		Metrics:      positionMetrics,
	})
	listUC := list.New(list.Dependencies{Trips: trips, Positions: points})
	createUC := create.New(create.Dependencies{
		Transactions: tx,
		Trips:        trips,
		Idempotency:  keys,
		Clock:        runtime,
		IDs:          runtime,
		Logger:       c.log,
		Metrics:      counters,
	}, create.Config{KeyTTL: c.cfg.Idempotency.KeyTTL})
	getUC := get.New(trips)
	events := outboxrepo.New(c.pool, c.cfg.DB.QueryTimeout)
	finishUC := finish.New(finish.Dependencies{
		Events:       events,
		Transactions: tx,
		Trips:        trips,
		Clock:        runtime,
		Logger:       c.log,
		Metrics:      counters,
	})
	var finisher tripgrpc.Finisher = finishUC
	if c.cfg.Brokers != "" {
		c.broker, err = broker.New(strings.Split(c.cfg.Brokers, ","), c.cfg.ConsumerGroup, c.cfg.EventsTopic, c.cfg.CommandsTopic, c.log, meter)
		if err != nil {
			return err
		}
		c.consumer, err = tripcommands.New(c.broker.Client, &command.Usecase{Transactions: tx, Inbox: commands.New(c.pool, c.cfg.DB.QueryTimeout), Create: createUC}, c.cfg.DLQTopic, c.log, c.broker.Publish, meter)
		if err != nil {
			return err
		}
		c.consumer.DrainTimeout = c.cfg.ShutdownTimeout
		c.broker.Retry = retries
		c.outbox, err = outboxworker.New(events, tx, c.broker, outboxworker.Config{PollInterval: c.cfg.Outbox.PollInterval, PublishTimeout: c.cfg.Resilience.PublishTimeout, BatchSize: c.cfg.Outbox.BatchSize, Topic: c.cfg.EventsTopic, Backoff: policy}, meter, c.log)
		if err != nil {
			return err
		}
	}
	interceptor, err := tripgrpc.Interceptor(c.log, meter)
	if err != nil {
		return err
	}
	c.grpcServer = grpc.NewServer(grpc.UnaryInterceptor(interceptor), grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithTracerProvider(c.telemetry.Traces), otelgrpc.WithMeterProvider(c.telemetry.Meters))))
	pb.RegisterTripServiceServer(c.grpcServer, &tripgrpc.Server{Create: createUC, Get: getUC, Finish: finisher, Save: saveUC, List: listUC})
	healthpb.RegisterHealthServer(c.grpcServer, health.NewServer())
	reflection.Register(c.grpcServer)
	mw, err := middleware.New(c.log, c.telemetry.Traces, meter)
	if err != nil {
		return err
	}

	handler := transport.NewHandler(transport.Dependencies{
		Create:        createhandler.New(createUC),
		Get:           gethandler.New(getUC),
		Finish:        finishhandler.New(finisher),
		SavePosition:  savehandler.New(saveUC),
		ListPositions: listhandler.New(listUC),
		Database:      c.pool,
	}, c.cfg.DB.QueryTimeout)
	c.server = transport.NewServer(c.cfg.HTTP, transport.NewRouter(handler, mw), c.log)
	c.cleanup = keycleanup.New(keys, c.cfg.Idempotency.CleanupInterval, c.log)
	return nil
}

func (c *Container) Migrate(ctx context.Context, command string) error {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.DB.QueryTimeout)
	defer cancel()
	return postgres.Migrate(ctx, c.pool, command, c.log)
}

func (c *Container) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", c.cfg.HTTP.Addr)
	if err != nil {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.ShutdownTimeout)
		defer cancel()
		return errors.Join(fmt.Errorf("listen: %w", err), c.Close(closeCtx))
	}

	consumerCtx, stopConsumer := context.WithCancel(context.WithoutCancel(ctx))
	defer stopConsumer()
	bgCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	var background sync.WaitGroup
	background.Go(func() { c.cleanup.Run(bgCtx) })
	if c.outbox != nil {
		background.Go(func() { c.outbox.Run(bgCtx) })
	}
	background.Go(func() { c.positions.Run(bgCtx) })
	serveErr := make(chan error, 3)
	grpcAddr := c.cfg.GRPCAddr
	if grpcAddr == "" {
		grpcAddr = "127.0.0.1:0"
	}
	grpcListener, e := net.Listen("tcp", grpcAddr)
	if e != nil {
		stop()
		_ = listener.Close()
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.ShutdownTimeout)
		defer cancel()
		background.Wait()
		return errors.Join(e, c.Close(closeCtx))
	}
	go func() { serveErr <- c.grpcServer.Serve(grpcListener) }()
	if c.broker != nil {
		background.Go(func() {
			c.consumer.Run(consumerCtx)
		})
	}
	go func() { serveErr <- c.server.Serve(listener) }()
	c.log.InfoContext(ctx, "http server started", slog.String("addr", listener.Addr().String()))
	var runErr error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			runErr = fmt.Errorf("http server: %w", err)
		}
	}

	stopConsumer()
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.ShutdownTimeout)
	defer cancel()
	if err := c.server.Shutdown(shutdownCtx); err != nil {
		runErr = errors.Join(runErr, err, c.server.Close())
	}

	grpcDone := make(chan struct{})
	go func() { c.grpcServer.GracefulStop(); close(grpcDone) }()
	select {
	case <-grpcDone:
	case <-shutdownCtx.Done():
		c.grpcServer.Stop()
	}
	stop()
	if err := c.positions.Wait(shutdownCtx); err != nil {
		c.log.ErrorContext(shutdownCtx, "position workers exceeded shutdown budget", slog.Any("error", err))
		runErr = errors.Join(runErr, err)
	}
	done := make(chan struct{})
	go func() { background.Wait(); close(done) }()
	select {
	case <-done:
	case <-shutdownCtx.Done():
		runErr = errors.Join(runErr, shutdownCtx.Err())
	}

	return errors.Join(runErr, c.Close(shutdownCtx))
}

func (c *Container) Close(ctx context.Context) error {
	var closeErr error
	if c.broker != nil {
		closeErr = errors.Join(closeErr, c.broker.Close(ctx))
	}
	if c.push != nil {
		c.push.Close()
	}
	// Final metric collection calls CountActive, so telemetry must flush while
	// the pool is still open. Tracing is shut down after metric collection.
	if c.telemetry != nil {
		closeErr = errors.Join(closeErr, c.telemetry.Shutdown(ctx))
	}

	if c.pool != nil {
		done := make(chan struct{})
		go func() { c.pool.Close(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			c.log.ErrorContext(ctx, "shutdown timeout exceeded, exiting forcibly", slog.Any("error", ctx.Err()))
			return errors.Join(closeErr, fmt.Errorf("close database pool: %w", ctx.Err()))
		}
	}

	if closeErr != nil {
		if ctx.Err() != nil {
			c.log.ErrorContext(ctx, "shutdown timeout exceeded, exiting forcibly", slog.Any("error", closeErr))
		}

		return fmt.Errorf("shutdown telemetry: %w", closeErr)
	}

	c.log.InfoContext(ctx, "service stopped")
	return nil
}
