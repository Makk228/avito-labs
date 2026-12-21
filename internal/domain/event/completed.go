// Package event defines durable integration-event payloads.
package event

import (
	"time"

	"github.com/google/uuid"

	"github.com/Makk228/avito-labs/internal/model"
)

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

func NewCompleted(t model.Trip) Completed {
	return Completed{EventID: uuid.NewString(), EventType: "trip.completed", TripID: t.ID, UserID: t.UserID, DriverID: t.DriverID, Price: t.Price, StartedAt: t.StartedAt, FinishedAt: t.FinishedAt, OccurredAt: *t.FinishedAt}
}
