package kafka

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Makk228/avito-labs/internal/model"
)

func TestCompletedEnvelope(t *testing.T) {
	now := time.Now().UTC()
	trip := model.Trip{ID: uuid.New(), UserID: uuid.New(), DriverID: uuid.New(), Price: 1450, StartedAt: now, FinishedAt: &now}
	r, eventErr := Event(trip)
	if eventErr != nil {
		t.Fatal(eventErr)
	}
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
