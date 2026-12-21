package event

import (
	"time"

	"github.com/google/uuid"
)

type Record struct {
	ID          uuid.UUID
	AggregateID uuid.UUID
	EventType   string
	Payload     []byte
	CreatedAt   time.Time
	Attempts    int
}
