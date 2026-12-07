package commands

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Makk228/avito-labs/internal/infra/postgres/transaction"
)

type Inbox struct{ Pool *pgxpool.Pool }

func (i *Inbox) Lock(ctx context.Context, id uuid.UUID) error {
	_, err := transaction.Conn(ctx, i.Pool).Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", id.String())
	return err
}

func (i *Inbox) Processed(ctx context.Context, id uuid.UUID) (bool, error) {
	var found bool
	err := transaction.Conn(ctx, i.Pool).QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM processed_commands WHERE command_id=$1)", id).Scan(&found)
	return found, err
}

func (i *Inbox) Insert(ctx context.Context, id, tripID uuid.UUID) error {
	_, err := transaction.Conn(ctx, i.Pool).Exec(ctx, "INSERT INTO processed_commands(command_id,trip_id) VALUES($1,$2)", id, tripID)
	return err
}
