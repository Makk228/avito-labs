package kafka

import (
	"encoding/json"
	"errors"
	"github.com/Makk228/avito-labs/internal/model"
	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"testing"
	"time"
)

func TestCompletedEnvelope(t *testing.T) {
	now := time.Now().UTC()
	trip := model.Trip{ID: uuid.New(), UserID: uuid.New(), DriverID: uuid.New(), Price: 1450, StartedAt: now, FinishedAt: &now}
	r := Event(trip)
	var e Completed
	if err := json.Unmarshal(r.Value, &e); err != nil {
		t.Fatal(err)
	}
	if string(r.Key) != trip.ID.String() || e.TripID != trip.ID || e.Price != 1450 || e.EventType != "trip.completed" {
		t.Fatal("invalid event")
	}
	if _, err := uuid.Parse(e.EventID); err != nil {
		t.Fatal(err)
	}
	h := map[string]string{}
	for _, v := range r.Headers {
		h[v.Key] = string(v.Value)
	}
	if h["event_id"] != e.EventID || h["content-type"] != "application/json" || h["event_type"] != e.EventType {
		t.Fatal("invalid headers")
	}
}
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
