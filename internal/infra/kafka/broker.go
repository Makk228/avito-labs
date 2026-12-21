package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Makk228/avito-labs/internal/domain/event"
	"github.com/Makk228/avito-labs/internal/infra/retry"
	"github.com/Makk228/avito-labs/internal/model"
)

type Broker struct {
	Retry        *retry.Retry
	registration metric.Registration
	Client       *kgo.Client
	Events       string
	Log          *slog.Logger
	Published    metric.Int64Counter
	Duration     metric.Float64Histogram
}

func New(seeds []string, group, events, commands string, log *slog.Logger, meter metric.Meter) (*Broker, error) {
	c, err := kgo.NewClient(kgo.SeedBrokers(seeds...), kgo.ConsumerGroup(group), kgo.ConsumeTopics(commands), kgo.DisableAutoCommit(), kgo.BlockRebalanceOnPoll(), kgo.RecordDeliveryTimeout(5*time.Second), kgo.RecordRetries(0), kgo.DisableIdempotentWrite(), kgo.MaxProduceRequestsInflightPerBroker(1))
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
	send := func(ctx context.Context) error {
		// The client may finish an in-flight write after cancellation. Keep its
		// record private and never wait past the task deadline for its callback.
		record := *r
		result := make(chan error, 1)
		b.Client.Produce(ctx, &record, func(_ *kgo.Record, err error) { result <- err })
		select {
		case err := <-result:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var err error
	if b.Retry == nil {
		err = send(ctx)
	} else {
		err = b.Retry.Do(ctx, "kafka.publish", send, retryable)
	}
	if r.Topic == b.Events {
		result := "ok"
		if err != nil {
			result = "error"
		}
		b.Published.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result), attribute.String("event_type", "trip.completed")))
	}
	b.Duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attribute.String("messaging.destination.name", r.Topic)))
	return err
}

type Completed = event.Completed

func Event(t model.Trip) (*kgo.Record, error) {
	if t.FinishedAt == nil {
		return nil, fmt.Errorf("completion event requires finished_at")
	}
	e := event.NewCompleted(t)
	v, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return &kgo.Record{Key: []byte(t.ID.String()), Value: v, Headers: []kgo.RecordHeader{{Key: "event_type", Value: []byte(e.EventType)}, {Key: "event_id", Value: []byte(e.EventID)}, {Key: "content-type", Value: []byte("application/json")}}}, nil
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

func retryable(err error) (bool, time.Duration) {
	if errors.Is(err, context.Canceled) {
		return false, -1
	}
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, kgo.ErrRecordTimeout) || kerr.IsRetriable(err) || errors.As(err, &netErr), -1
}
