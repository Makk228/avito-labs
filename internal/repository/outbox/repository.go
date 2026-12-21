// Package outbox stores events in the caller's PostgreSQL transaction.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Masterminds/squirrel"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Makk228/avito-labs/internal/domain/event"
	"github.com/Makk228/avito-labs/internal/infra/postgres/transaction"
	"github.com/Makk228/avito-labs/internal/model"
)

type Repository struct {
	pool    *pgxpool.Pool
	timeout time.Duration
}

func New(pool *pgxpool.Pool, timeout time.Duration) *Repository {
	return &Repository{pool: pool, timeout: timeout}
}

var psql = squirrel.StatementBuilder.PlaceholderFormat(squirrel.Dollar)

func (r *Repository) Enqueue(ctx context.Context, trip model.Trip) error {
	if trip.FinishedAt == nil {
		return fmt.Errorf("completion event requires finished_at")
	}
	value := event.NewCompleted(trip)
	payload, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode outbox event: %w", err)
	}
	query, args, err := psql.Insert("outbox_events").Columns("id", "aggregate_type", "aggregate_id", "event_type", "payload").Values(value.EventID, "trip", trip.ID, value.EventType, payload).ToSql()
	if err != nil {
		return err
	}
	return r.exec(ctx, query, args...)
}

// Claim must run within TxManager.Do. An earlier pending event blocks later
// events of the same aggregate even if another publisher holds its row lock.
func (r *Repository) Claim(ctx context.Context, limit int) ([]event.Record, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("outbox batch size must be positive")
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	query, args, err := psql.Select("e.id", "e.aggregate_id", "e.event_type", "e.payload", "e.created_at", "e.attempts").From("outbox_events e").
		Where("e.published_at IS NULL AND e.next_attempt_at <= clock_timestamp()").
		Where(`NOT EXISTS (SELECT 1 FROM outbox_events earlier WHERE earlier.aggregate_type=e.aggregate_type AND earlier.aggregate_id=e.aggregate_id AND earlier.published_at IS NULL AND (earlier.created_at,earlier.id) < (e.created_at,e.id))`).
		OrderBy("e.created_at", "e.id").Limit(uint64(limit)).Suffix("FOR UPDATE OF e SKIP LOCKED").ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := transaction.Conn(ctx, r.pool).Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("claim outbox: %w", err)
	}
	defer rows.Close()
	events := make([]event.Record, 0, limit)
	for rows.Next() {
		var e event.Record
		if err := rows.Scan(&e.ID, &e.AggregateID, &e.EventType, &e.Payload, &e.CreatedAt, &e.Attempts); err != nil {
			return nil, fmt.Errorf("scan outbox: %w", err)
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

func (r *Repository) Published(ctx context.Context, id uuid.UUID) error {
	query, args, err := psql.Update("outbox_events").Set("published_at", squirrel.Expr("clock_timestamp()")).Set("last_error", nil).Where(squirrel.Eq{"id": id}).ToSql()
	if err != nil {
		return err
	}
	return r.exec(ctx, query, args...)
}

func (r *Repository) Failed(ctx context.Context, id uuid.UUID, delay time.Duration, cause error) error {
	query, args, err := psql.Update("outbox_events").Set("attempts", squirrel.Expr("attempts + 1")).Set("last_error", cause.Error()).Set("next_attempt_at", squirrel.Expr("clock_timestamp() + (? * interval '1 second')", delay.Seconds())).Where(squirrel.Eq{"id": id}).ToSql()
	if err != nil {
		return err
	}
	return r.exec(ctx, query, args...)
}

func (r *Repository) Stats(ctx context.Context) (int64, float64, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	query, args, err := psql.Select("count(*)", "COALESCE(GREATEST(0,EXTRACT(EPOCH FROM clock_timestamp()-MIN(created_at))),0)").From("outbox_events").Where("published_at IS NULL").ToSql()
	if err != nil {
		return 0, 0, err
	}
	var count int64
	var age float64
	if err := transaction.Conn(ctx, r.pool).QueryRow(ctx, query, args...).Scan(&count, &age); err != nil {
		return 0, 0, fmt.Errorf("outbox statistics: %w", err)
	}
	return count, age, nil
}

func (r *Repository) exec(ctx context.Context, query string, args ...any) error {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	if _, err := transaction.Conn(ctx, r.pool).Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("persist outbox: %w", err)
	}
	return nil
}
