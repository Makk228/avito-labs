package kafka

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Makk228/avito-labs/internal/model"
)

type finisher interface {
	Finish(context.Context, uuid.UUID) (model.Trip, error)
}
type Broker struct {
	registration metric.Registration
	Client       *kgo.Client
	Events       string
	Log          *slog.Logger
	Published    metric.Int64Counter
	Duration     metric.Float64Histogram
}

func New(seeds []string, group, events, commands string, log *slog.Logger, meter metric.Meter) (*Broker, error) {
	c, err := kgo.NewClient(kgo.SeedBrokers(seeds...), kgo.ConsumerGroup(group), kgo.ConsumeTopics(commands), kgo.DisableAutoCommit(), kgo.BlockRebalanceOnPoll(), kgo.RecordDeliveryTimeout(5*time.Second))
	if err != nil {
		return nil, err
	}
	p, err := meter.Int64Counter("tripgo.events.published")
	if err != nil {
		c.Close()
		return nil, err
	}
	d, err := meter.Float64Histogram("messaging.publish.duration", metric.WithUnit("s"))
	if err != nil {
		c.Close()
		return nil, err
	}
	gauge, err := meter.Int64ObservableGauge("tripgo.consumer.lag")
	if err != nil {
		c.Close()
		return nil, err
	}
	admin := kadm.NewClient(c)
	registration, err := meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		groups, err := admin.Lag(ctx, group)
		if err != nil {
			return err
		}
		if err := groups.Error(); err != nil {
			return err
		}
		value, ok := groups[group]
		if !ok {
			return nil
		}
		for _, p := range value.Lag.Sorted() {
			if p.Err != nil {
				return p.Err
			}
		}
		o.ObserveInt64(gauge, value.Lag.Total())
		return nil
	}, gauge)
	if err != nil {
		c.Close()
		return nil, err
	}
	return &Broker{Client: c, Events: events, Log: log, Published: p, Duration: d, registration: registration}, nil
}

func (b *Broker) Publish(ctx context.Context, r *kgo.Record) error {
	start := time.Now()
	err := b.Client.ProduceSync(ctx, r).FirstErr()
	b.Duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attribute.String("messaging.destination.name", r.Topic)))
	return err
}

type Completed struct {
	EventID    string     `json:"event_id"`
	EventType  string     `json:"event_type"`
	TripID     uuid.UUID  `json:"trip_id"`
	UserID     uuid.UUID  `json:"user_id"`
	DriverID   uuid.UUID  `json:"driver_id"`
	Price      int64      `json:"price"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	OccurredAt time.Time  `json:"occurred_at"`
}

func Event(t model.Trip) (*kgo.Record, error) {
	e := Completed{uuid.NewString(), "trip.completed", t.ID, t.UserID, t.DriverID, t.Price, t.StartedAt, t.FinishedAt, time.Now().UTC()}
	v, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return &kgo.Record{Key: []byte(t.ID.String()), Value: v, Headers: []kgo.RecordHeader{{Key: "event_type", Value: []byte(e.EventType)}, {Key: "event_id", Value: []byte(e.EventID)}, {Key: "content-type", Value: []byte("application/json")}}}, nil
}

type Finisher struct {
	Base   finisher
	Broker *Broker
}

func (f *Finisher) Finish(ctx context.Context, id uuid.UUID) (model.Trip, error) {
	t, e := f.Base.Finish(ctx, id)
	if e != nil {
		return t, e
	}
	r, err := Event(t)
	if err != nil {
		f.Broker.Log.ErrorContext(ctx, "encode completion failed", "error", err)
		f.Broker.Published.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error"), attribute.String("event_type", "trip.completed")))
		return t, nil
	}
	r.Topic = f.Broker.Events
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	result := "ok"
	if e = f.Broker.Publish(c, r); e != nil {
		result = "error"
		f.Broker.Log.ErrorContext(ctx, "publish completion failed", "error", e, "trip_id", id)
	}
	f.Broker.Published.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result), attribute.String("event_type", "trip.completed")))
	return t, nil
}

func (b *Broker) Close(ctx context.Context) error {
	err := b.registration.Unregister()
	b.Client.AllowRebalance()
	leaveCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if leaveErr := b.Client.LeaveGroupContext(leaveCtx); leaveErr != nil {
		b.Log.WarnContext(ctx, "leaving Kafka group without broker acknowledgement", "error", leaveErr)
	}
	b.Client.Close()
	return err
}
