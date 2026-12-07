package kafka

import (
	"context"
	"encoding/json"
	"fmt"
	transport "github.com/Makk228/avito-labs/internal/grpc/trip"
	"github.com/Makk228/avito-labs/internal/infra/postgres/transaction"
	"github.com/Makk228/avito-labs/internal/model"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"log/slog"
	"strconv"
	"sync"
	"time"
)

type Broker struct {
	Client                *kgo.Client
	Events, Commands, DLQ string
	Log                   *slog.Logger
	Pool                  *pgxpool.Pool
	Tx                    *transaction.TxManager
	Create                transport.Creator
	Published, Consumed   metric.Int64Counter
}

func New(seeds []string, group, events, commands, dlq string, log *slog.Logger, meter metric.Meter) (*Broker, error) {
	c, e := kgo.NewClient(kgo.SeedBrokers(seeds...), kgo.ConsumerGroup(group), kgo.ConsumeTopics(commands), kgo.DisableAutoCommit(), kgo.BlockRebalanceOnPoll(), kgo.ProducerBatchCompression(kgo.NoCompression()), kgo.RecordDeliveryTimeout(5*time.Second))
	if e != nil {
		return nil, e
	}
	p, e := meter.Int64Counter("tripgo.events.published")
	if e != nil {
		c.Close()
		return nil, e
	}
	n, e := meter.Int64Counter("tripgo.commands.consumed")
	if e != nil {
		c.Close()
		return nil, e
	}
	return &Broker{Client: c, Events: events, Commands: commands, DLQ: dlq, Log: log, Published: p, Consumed: n}, nil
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

func Event(t model.Trip) *kgo.Record {
	e := Completed{uuid.NewString(), "trip.completed", t.ID, t.UserID, t.DriverID, t.Price, t.StartedAt, t.FinishedAt, time.Now().UTC()}
	v, _ := json.Marshal(e)
	return &kgo.Record{Key: []byte(t.ID.String()), Value: v, Headers: []kgo.RecordHeader{{Key: "event_type", Value: []byte(e.EventType)}, {Key: "event_id", Value: []byte(e.EventID)}, {Key: "content-type", Value: []byte("application/json")}}}
}

type Finisher struct {
	Base   transport.Finisher
	Broker *Broker
}

func (f *Finisher) Finish(ctx context.Context, id uuid.UUID) (model.Trip, error) {
	t, e := f.Base.Finish(ctx, id)
	if e != nil {
		return t, e
	}
	r := Event(t)
	r.Topic = f.Broker.Events
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	result := "success"
	if e = f.Broker.Client.ProduceSync(c, r).FirstErr(); e != nil {
		result = "error"
		f.Broker.Log.ErrorContext(ctx, "publish completion failed", "error", e, "trip_id", id)
	}
	f.Broker.Published.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
	return t, nil
}

type Command struct {
	CommandID uuid.UUID `json:"command_id"`
	model.NewTrip
	IssuedAt time.Time `json:"issued_at"`
}

func (b *Broker) Handle(ctx context.Context, r *kgo.Record) (string, error) {
	var c Command
	if e := json.Unmarshal(r.Value, &c); e != nil {
		return "error", e
	}
	if c.CommandID == uuid.Nil || c.IssuedAt.IsZero() {
		return "error", fmt.Errorf("command_id and issued_at required")
	}
	if string(r.Key) != c.DriverID.String() {
		return "error", fmt.Errorf("key must equal driver_id")
	}
	if e := c.NewTrip.Validate(); e != nil {
		return "error", e
	}
	result := "success"
	e := b.Tx.Do(ctx, func(ctx context.Context) error {
		conn := transaction.Conn(ctx, b.Pool)
		if _, e := conn.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", c.CommandID.String()); e != nil {
			return e
		}
		var found bool
		if e := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM processed_commands WHERE command_id=$1)", c.CommandID).Scan(&found); e != nil {
			return e
		}
		if found {
			result = "duplicate"
			return nil
		}
		t, e := b.Create.Create(ctx, c.NewTrip, nil)
		if e != nil {
			return e
		}
		_, e = conn.Exec(ctx, "INSERT INTO processed_commands(command_id,trip_id) VALUES($1,$2)", c.CommandID, t.Trip.ID)
		return e
	})
	return result, e
}
func DeadLetter(r *kgo.Record, topic string, err error) *kgo.Record {
	h := append([]kgo.RecordHeader{}, r.Headers...)
	for k, v := range map[string]string{"dlq.reason": "processing_error", "dlq.error": err.Error(), "dlq.original_topic": r.Topic, "dlq.original_partition": strconv.Itoa(int(r.Partition)), "dlq.original_offset": strconv.FormatInt(r.Offset, 10), "dlq.occurred_at": time.Now().UTC().Format(time.RFC3339)} {
		h = append(h, kgo.RecordHeader{Key: k, Value: []byte(v)})
	}
	return &kgo.Record{Topic: topic, Key: r.Key, Value: r.Value, Headers: h}
}
func (b *Broker) Run(ctx context.Context) error {
	for {
		fetches := b.Client.PollRecords(ctx, 100)
		if ctx.Err() != nil {
			b.Client.AllowRebalance()
			return nil
		}
		if fetches.IsClientClosed() {
			return nil
		}
		for _, e := range fetches.Errors() {
			b.Log.ErrorContext(ctx, "kafka fetch failed", "error", e.Err)
		}
		var wg sync.WaitGroup
		sem := make(chan struct{}, 4)
		errs := make(chan error, 100)
		fetches.EachPartition(func(p kgo.FetchTopicPartition) {
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				for _, r := range p.Records {
					if ctx.Err() != nil {
						return
					}
					work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					result, e := b.Handle(work, r)
					if e != nil {
						result = "dlq"
						b.Log.ErrorContext(work, "command sent to DLQ", "error", e)
						e = b.Client.ProduceSync(work, DeadLetter(r, b.DLQ, e)).FirstErr()
					}
					if e == nil {
						e = b.Client.CommitRecords(work, r)
					}
					b.Consumed.Add(work, 1, metric.WithAttributes(attribute.String("result", result)))
					cancel()
					if e != nil {
						errs <- e
						return
					}
				}
			}()
		})
		wg.Wait()
		close(errs)
		b.Client.AllowRebalance()
		for e := range errs {
			return e
		}
	}
}
