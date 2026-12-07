package tripcommands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/Makk228/avito-labs/internal/model"
)

func TestDLQPreservesPayload(t *testing.T) {
	r := &kgo.Record{Topic: "commands", Partition: 2, Offset: 42, Key: []byte("driver"), Value: []byte("bad json"), Headers: []kgo.RecordHeader{{Key: "traceparent", Value: []byte("trace")}}}
	d := DeadLetter(r, "dlq", errors.New("invalid"))
	if string(d.Value) != string(r.Value) || string(d.Key) != string(r.Key) || d.Topic != "dlq" || len(r.Headers) != 1 {
		t.Fatal("original changed")
	}
	h := map[string]string{}
	for _, v := range d.Headers {
		h[v.Key] = string(v.Value)
	}
	for _, k := range []string{"dlq.reason", "dlq.error", "dlq.original_topic", "dlq.original_partition", "dlq.original_offset", "dlq.occurred_at", "traceparent"} {
		if h[k] == "" {
			t.Fatal(k)
		}
	}
	if h["dlq.original_offset"] != "42" || h["dlq.original_partition"] != "2" {
		t.Fatal("coordinates changed")
	}
}

type fakeProcessor struct {
	calls int
	err   error
}

func (p *fakeProcessor) Execute(context.Context, uuid.UUID, model.NewTrip) (string, error) {
	p.calls++
	return "ok", p.err
}

func validRecord() *kgo.Record {
	driver := uuid.New()
	value, _ := json.Marshal(Command{CommandID: uuid.New(), NewTrip: model.NewTrip{UserID: uuid.New(), DriverID: driver, Price: 100}, IssuedAt: time.Now()})
	return &kgo.Record{Key: []byte(driver.String()), Value: value}
}

func TestProcessingAndDLQOrder(t *testing.T) {
	for _, bad := range []bool{false, true} {
		t.Run(fmt.Sprint(bad), func(t *testing.T) {
			p := &fakeProcessor{}
			c, err := New(nil, p, "dlq", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, noop.NewMeterProvider().Meter("test"))
			if err != nil {
				t.Fatal(err)
			}
			var calls []string
			c.Publish = func(context.Context, *kgo.Record) error { calls = append(calls, "dlq"); return nil }
			r := validRecord()
			if bad {
				r.Value = []byte("invalid")
			}
			commit := func(context.Context, *kgo.Record) error { calls = append(calls, "commit"); return nil }
			if err := c.Process(context.Background(), r, commit); err != nil {
				t.Fatal(err)
			}
			if bad && strings.Join(calls, ",") != "dlq,commit" {
				t.Fatal(calls)
			}
			if !bad && (p.calls != 1 || strings.Join(calls, ",") != "commit") {
				t.Fatal(calls)
			}
			if err := c.Process(context.Background(), validRecord(), commit); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDLQFailureDoesNotCommitOrReprocess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &fakeProcessor{err: errors.New("rejected")}
	c, err := New(nil, p, "dlq", slog.New(slog.NewTextHandler(io.Discard, nil)), nil, noop.NewMeterProvider().Meter("test"))
	if err != nil {
		t.Fatal(err)
	}
	c.Publish = func(context.Context, *kgo.Record) error { cancel(); return errors.New("offline") }
	err = c.Process(ctx, validRecord(), func(context.Context, *kgo.Record) error { t.Fatal("committed before DLQ"); return nil })
	if !errors.Is(err, context.Canceled) || p.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, p.calls)
	}
}

func TestDeliveryRecoversWithoutRepeatingHandler(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	p := &fakeProcessor{err: errors.New("reject")}
	var deliveries, commits int
	c, err := New(nil, p, "dlq", slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context, *kgo.Record) error {
		deliveries++
		if deliveries == 1 {
			return errors.New("offline")
		}
		return nil
	}, noop.NewMeterProvider().Meter("test"))
	if err != nil {
		t.Fatal(err)
	}
	err = c.Process(ctx, validRecord(), func(context.Context, *kgo.Record) error { commits++; return nil })
	if err != nil || deliveries != 2 || commits != 1 || p.calls != 1 {
		t.Fatalf("err=%v deliveries=%d commits=%d handled=%d", err, deliveries, commits, p.calls)
	}
}
