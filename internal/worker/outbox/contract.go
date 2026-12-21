//go:generate go run go.uber.org/mock/mockgen -source contract.go -destination mocks_test.go -package outbox
package outbox

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/Makk228/avito-labs/internal/domain/event"
)

type repository interface {
	Claim(context.Context, int) ([]event.Record, error)
	Published(context.Context, uuid.UUID) error
	Failed(context.Context, uuid.UUID, time.Duration, error) error
	Stats(context.Context) (int64, float64, error)
}
type transactions interface {
	Do(context.Context, func(context.Context) error) error
}
type publisher interface {
	Publish(context.Context, *kgo.Record) error
}
