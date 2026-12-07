package commands

import (
	"context"
	"fmt"
	"time"

	"github.com/Masterminds/squirrel"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Makk228/avito-labs/internal/infra/postgres/transaction"
)

type Inbox struct {
	pool    *pgxpool.Pool
	timeout time.Duration
}

func New(pool *pgxpool.Pool, timeout time.Duration) *Inbox {
	return &Inbox{pool: pool, timeout: timeout}
}

var psql = squirrel.StatementBuilder.PlaceholderFormat(squirrel.Dollar)

func (i *Inbox) Lock(ctx context.Context, id uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, i.timeout)
	defer cancel()
	query, args, err := psql.Select().Column(squirrel.Expr("pg_advisory_xact_lock(hashtextextended(?, 0))", id.String())).ToSql()
	if err != nil {
		return fmt.Errorf("build command lock query: %w", err)
	}
	if _, err := transaction.Conn(ctx, i.pool).Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("lock command: %w", err)
	}
	return nil
}

func (i *Inbox) Processed(ctx context.Context, id uuid.UUID) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, i.timeout)
	defer cancel()
	query, args, err := psql.Select("count(*) > 0").From("processed_commands").Where(squirrel.Eq{"command_id": id}).ToSql()
	if err != nil {
		return false, fmt.Errorf("build processed command query: %w", err)
	}
	var found bool
	if err := transaction.Conn(ctx, i.pool).QueryRow(ctx, query, args...).Scan(&found); err != nil {
		return false, fmt.Errorf("read processed command: %w", err)
	}
	return found, nil
}

func (i *Inbox) Insert(ctx context.Context, id, tripID uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, i.timeout)
	defer cancel()
	query, args, err := psql.Insert("processed_commands").Columns("command_id", "trip_id").Values(id, tripID).ToSql()
	if err != nil {
		return fmt.Errorf("build processed command insert: %w", err)
	}
	if _, err := transaction.Conn(ctx, i.pool).Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("insert processed command: %w", err)
	}
	return nil
}
