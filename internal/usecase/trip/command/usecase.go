package command

import (
	"context"

	"github.com/google/uuid"

	"github.com/Makk228/avito-labs/internal/model"
)

type Transactions interface {
	Do(context.Context, func(context.Context) error) error
}
type Inbox interface {
	Lock(context.Context, uuid.UUID) error
	Processed(context.Context, uuid.UUID) (bool, error)
	Insert(context.Context, uuid.UUID, uuid.UUID) error
}
type Creator interface {
	Create(context.Context, model.NewTrip, *uuid.UUID) (model.CreateTripResult, error)
}
type Usecase struct {
	Transactions Transactions
	Inbox        Inbox
	Create       Creator
}

func (u *Usecase) Execute(ctx context.Context, id uuid.UUID, in model.NewTrip) (string, error) {
	result := "ok"
	err := u.Transactions.Do(ctx, func(ctx context.Context) error {
		if err := u.Inbox.Lock(ctx, id); err != nil {
			return err
		}
		found, err := u.Inbox.Processed(ctx, id)
		if err != nil {
			return err
		}
		if found {
			result = "duplicate"
			return nil
		}
		t, err := u.Create.Create(ctx, in, nil)
		if err != nil {
			return err
		}
		return u.Inbox.Insert(ctx, id, t.Trip.ID)
	})
	return result, err
}
