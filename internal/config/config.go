// Package config parses and validates environment configuration.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/go-playground/validator/v10"
)

type Config struct {
	Resilience      Resilience
	Outbox          Outbox
	GRPCAddr        string        `env:"GRPC_ADDR" envDefault:":9091"`
	Brokers         string        `env:"BROKER_BROKERS"`
	EventsTopic     string        `env:"TRIP_EVENTS_TOPIC" envDefault:"trip.events.v1"`
	CommandsTopic   string        `env:"TRIP_COMMANDS_TOPIC" envDefault:"trip.commands.v1"`
	DLQTopic        string        `env:"TRIP_COMMANDS_DLQ_TOPIC" envDefault:"trip.commands.v1.dlq"`
	ConsumerGroup   string        `env:"CONSUMER_GROUP" envDefault:"trip-service"`
	LogLevel        slog.Level    `env:"LOG_LEVEL,required,notEmpty" validate:"oneof=-4 0 4 8"`
	ShutdownTimeout time.Duration `env:"SHUTDOWN_TIMEOUT,required,notEmpty" validate:"gt=0"`
	HTTP            HTTP
	DB              DB
	Idempotency     Idempotency
	Telemetry       Telemetry
	Positions       Positions
	Push            Push
}

type Positions struct {
	CheckInterval time.Duration `env:"POSITION_CHECK_INTERVAL" envDefault:"30s" validate:"gt=0"`
	StaleAfter    time.Duration `env:"POSITION_STALE_AFTER" envDefault:"60s" validate:"gt=0"`
	Workers       int           `env:"POSITION_WORKERS" envDefault:"4" validate:"gt=0"`
	QueueSize     int           `env:"POSITION_QUEUE_SIZE" envDefault:"100" validate:"gt=0"`
}

type Push struct {
	GRPCAddr       string        `env:"PUSH_GRPC_ADDR"`
	URL            string        `env:"PUSH_HTTP_URL" validate:"required_without=GRPCAddr,omitempty,http_url"`
	RequestTimeout time.Duration `env:"PUSH_REQUEST_TIMEOUT" envDefault:"1s" validate:"gt=0"`
}

type HTTP struct {
	Addr              string        `env:"HTTP_ADDR,required,notEmpty" validate:"required"`
	ReadTimeout       time.Duration `env:"HTTP_READ_TIMEOUT,required,notEmpty" validate:"gt=0"`
	ReadHeaderTimeout time.Duration `env:"HTTP_READ_HEADER_TIMEOUT,required,notEmpty" validate:"gt=0"`
	WriteTimeout      time.Duration `env:"HTTP_WRITE_TIMEOUT,required,notEmpty" validate:"gt=0"`
	IdleTimeout       time.Duration `env:"HTTP_IDLE_TIMEOUT,required,notEmpty" validate:"gt=0"`
}

type DB struct {
	URL             string        `env:"DATABASE_URL,required,notEmpty" validate:"required"`
	MaxConns        int32         `env:"DATABASE_MAX_CONNS,required,notEmpty" validate:"gt=0"`
	MinConns        int32         `env:"DATABASE_MIN_CONNS,required,notEmpty" validate:"gte=0,ltefield=MaxConns"`
	MaxConnLifetime time.Duration `env:"DATABASE_MAX_CONN_LIFETIME,required,notEmpty" validate:"gt=0"`
	ConnectTimeout  time.Duration `env:"DATABASE_CONNECT_TIMEOUT,required,notEmpty" validate:"gt=0"`
	QueryTimeout    time.Duration `env:"DATABASE_QUERY_TIMEOUT,required,notEmpty" validate:"gt=0"`
}

type Idempotency struct {
	KeyTTL          time.Duration `env:"IDEMPOTENCY_KEY_TTL,required,notEmpty" validate:"gt=0"`
	CleanupInterval time.Duration `env:"IDEMPOTENCY_CLEANUP_INTERVAL,required,notEmpty" validate:"gt=0"`
}

type Telemetry struct {
	Version    string   `env:"SERVICE_VERSION,required,notEmpty" validate:"required"`
	Endpoint   string   `env:"OTEL_EXPORTER_OTLP_ENDPOINT,required,notEmpty" validate:"http_url"`
	Protocol   string   `env:"OTEL_EXPORTER_OTLP_PROTOCOL,required,notEmpty" validate:"oneof=grpc http/protobuf"`
	Sampler    string   `env:"OTEL_TRACES_SAMPLER,required,notEmpty" validate:"oneof=always_on always_off traceidratio parentbased_always_on parentbased_always_off parentbased_traceidratio"`
	SamplerArg *float64 `env:"OTEL_TRACES_SAMPLER_ARG" validate:"required_if=Sampler traceidratio,required_if=Sampler parentbased_traceidratio,omitempty,gte=0,lte=1"`
}

func Load() (Config, error) {
	var cfg Config
	parseErr := env.ParseWithOptions(&cfg, env.Options{Environment: environment()})

	rules := validator.New(validator.WithRequiredStructEnabled())
	rules.RegisterTagNameFunc(func(field reflect.StructField) string {
		name, _, _ := strings.Cut(field.Tag.Get("env"), ",")
		if name != "" {
			return name
		}

		return field.Name
	})

	if err := errors.Join(parseErr, rules.Struct(cfg)); err != nil {
		return Config{}, fmt.Errorf("invalid configuration: %w", err)
	}

	return cfg, nil
}

func environment() map[string]string {
	values := make(map[string]string)
	for _, entry := range os.Environ() {
		key, value, found := strings.Cut(entry, "=")
		if found {
			values[key] = strings.TrimSpace(value)
		}
	}

	return values
}

// Resilience applies one bounded policy to push attempts and broker publication.
type Resilience struct {
	MaxAttempts    int           `env:"PUSH_RETRY_MAX_ATTEMPTS" envDefault:"3" validate:"gt=0"`
	Initial        time.Duration `env:"PUSH_BACKOFF_INITIAL" envDefault:"100ms" validate:"gt=0"`
	Max            time.Duration `env:"PUSH_BACKOFF_MAX" envDefault:"2s" validate:"gtefield=Initial"`
	Multiplier     float64       `env:"PUSH_BACKOFF_MULTIPLIER" envDefault:"2" validate:"gte=1"`
	Jitter         float64       `env:"PUSH_BACKOFF_JITTER" envDefault:"0.2" validate:"gt=0,lte=1"`
	RPS            float64       `env:"PUSH_RATE_LIMIT_RPS" envDefault:"20" validate:"gt=0"`
	Burst          int           `env:"PUSH_RATE_LIMIT_BURST" envDefault:"40" validate:"gt=0"`
	TaskTimeout    time.Duration `env:"PUSH_TASK_TIMEOUT" envDefault:"3s" validate:"gt=0"`
	PublishTimeout time.Duration `env:"BROKER_PUBLISH_TIMEOUT" envDefault:"5s" validate:"gt=0"`
}
type Outbox struct {
	PollInterval time.Duration `env:"OUTBOX_POLL_INTERVAL" envDefault:"1s" validate:"gt=0"`
	BatchSize    int           `env:"OUTBOX_BATCH_SIZE" envDefault:"100" validate:"gt=0"`
}
