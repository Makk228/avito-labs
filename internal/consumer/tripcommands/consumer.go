package tripcommands

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/Makk228/avito-labs/internal/model"
)

type Processor interface {
	Execute(context.Context, uuid.UUID, model.NewTrip) (string, error)
}
type Consumer struct {
	DrainTimeout time.Duration
	Client       *kgo.Client
	Processor    Processor
	DLQ          string
	Log          *slog.Logger
	Publish      func(context.Context, *kgo.Record) error
	Count        metric.Int64Counter
}

func New(client *kgo.Client, p Processor, dlq string, log *slog.Logger, publish func(context.Context, *kgo.Record) error, m metric.Meter) (*Consumer, error) {
	count, err := m.Int64Counter("tripgo.commands.consumed")
	if err != nil {
		return nil, err
	}
	return &Consumer{DrainTimeout: 10 * time.Second, Client: client, Processor: p, DLQ: dlq, Log: log, Publish: publish, Count: count}, nil
}

type Command struct {
	CommandID uuid.UUID `json:"command_id"`
	model.NewTrip
	IssuedAt time.Time `json:"issued_at"`
}

func (c *Consumer) Handle(ctx context.Context, r *kgo.Record) (string, error) {
	if err := requiredFields(r.Value, "command_id", "user_id", "driver_id", "start_point", "end_point", "price", "issued_at"); err != nil {
		return "", err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(r.Value, &raw); err != nil {
		return "", err
	}
	for _, field := range []string{"start_point", "end_point"} {
		if err := requiredFields(raw[field], "latitude", "longitude"); err != nil {
			return "", fmt.Errorf("%s: %w", field, err)
		}
	}
	var cmd Command
	if err := json.Unmarshal(r.Value, &cmd); err != nil {
		return "", err
	}
	if cmd.CommandID == uuid.Nil || cmd.IssuedAt.IsZero() {
		return "", fmt.Errorf("command_id and issued_at required")
	}
	if string(r.Key) != cmd.DriverID.String() {
		return "", fmt.Errorf("key must equal driver_id")
	}
	if err := cmd.Validate(); err != nil {
		return "", err
	}
	return c.Processor.Execute(ctx, cmd.CommandID, cmd.NewTrip)
}

func DeadLetter(r *kgo.Record, topic string, err error) *kgo.Record {
	h := append([]kgo.RecordHeader{}, r.Headers...)
	for k, v := range map[string]string{"dlq.reason": "processing_error", "dlq.error": err.Error(), "dlq.original_topic": r.Topic, "dlq.original_partition": strconv.Itoa(int(r.Partition)), "dlq.original_offset": strconv.FormatInt(r.Offset, 10), "dlq.occurred_at": time.Now().UTC().Format(time.RFC3339)} {
		h = append(h, kgo.RecordHeader{Key: k, Value: []byte(v)})
	}
	return &kgo.Record{Topic: topic, Key: r.Key, Value: r.Value, Headers: h}
}

func wait(ctx context.Context) error {
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Delivery is retried, never the application handler. Until delivery/commit
// succeeds no later offset in this partition can be acknowledged.
func (c *Consumer) deliver(ctx context.Context, fn func(context.Context) error) error {
	for {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := fn(attempt)
		cancel()
		if err == nil {
			return nil
		}
		c.Log.ErrorContext(ctx, "broker operation failed; awaiting recovery", "error", err)
		if err := wait(ctx); err != nil {
			return err
		}
	}
}

func (c *Consumer) Process(ctx context.Context, r *kgo.Record, commit func(context.Context, *kgo.Record) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	result, err := c.Handle(ctx, r)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		dlq := DeadLetter(r, c.DLQ, err)
		c.Log.ErrorContext(ctx, "command rejected", "error", err)
		if err = c.deliver(ctx, func(ctx context.Context) error { return c.Publish(ctx, dlq) }); err != nil {
			return err
		}
		result = "dlq"
	}
	if err := c.deliver(ctx, func(ctx context.Context) error { return commit(ctx, r) }); err != nil {
		return err
	}
	c.Count.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
	return nil
}

func (c *Consumer) Run(ctx context.Context) {
	for {
		fetches := c.Client.PollRecords(ctx, 100)
		if ctx.Err() != nil || fetches.IsClientClosed() {
			c.Client.AllowRebalance()
			return
		}
		for _, e := range fetches.Errors() {
			c.Log.ErrorContext(ctx, "kafka fetch failed", "error", e.Err)
		}
		var wg sync.WaitGroup
		sem := make(chan struct{}, 4)
		fetches.EachPartition(func(p kgo.FetchTopicPartition) {
			if len(p.Records) == 0 {
				return
			}
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				for _, r := range p.Records {
					if ctx.Err() != nil {
						return
					}
					work, cancel := context.WithCancel(context.WithoutCancel(ctx))
					done := make(chan struct{})
					go func() {
						select {
						case <-ctx.Done():
							timer := time.NewTimer(c.DrainTimeout)
							defer timer.Stop()
							select {
							case <-timer.C:
								cancel()
							case <-done:
							}
						case <-done:
						}
					}()
					err := c.Process(work, r, func(ctx context.Context, r *kgo.Record) error { return c.Client.CommitRecords(ctx, r) })
					close(done)
					cancel()
					if err != nil {
						return
					}
				}
			}()
		})
		wg.Wait()
		c.Client.AllowRebalance()
	}
}

func requiredFields(data []byte, names ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range names {
		value, ok := fields[name]
		if !ok || string(value) == "null" {
			return fmt.Errorf("required field %s is missing", name)
		}
	}
	return nil
}
