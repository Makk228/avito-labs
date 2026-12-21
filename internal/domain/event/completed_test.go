package event

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Makk228/avito-labs/internal/model"
)

func TestCompletedPayload(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)
	trip := model.Trip{ID: uuid.New(), UserID: uuid.New(), DriverID: uuid.New(), Price: 100, StartedAt: at.Add(-time.Minute), FinishedAt: &at}
	event := NewCompleted(trip)
	_, err := uuid.Parse(event.EventID)
	require.NoError(t, err)
	require.Equal(t, trip.ID, event.TripID)
	require.Equal(t, trip.UserID, event.UserID)
	require.Equal(t, trip.DriverID, event.DriverID)
	require.Equal(t, trip.Price, event.Price)
	require.Equal(t, trip.StartedAt, event.StartedAt)
	require.Equal(t, at, event.OccurredAt)
	require.Equal(t, at, *event.FinishedAt)
	value, err := json.Marshal(event)
	require.NoError(t, err)
	require.Contains(t, string(value), `"event_type":"trip.completed"`)
}
