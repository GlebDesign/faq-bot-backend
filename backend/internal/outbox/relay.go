package outbox

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"faqbot/backend/internal/messaging"
	"faqbot/backend/internal/repository"
)

type publisher interface {
	Publish(context.Context, messaging.Message) error
}

type Relay struct {
	pool *sql.DB
	pub  publisher
	log  *slog.Logger
}

func New(pool *sql.DB, pub publisher, log *slog.Logger) *Relay {
	return &Relay{pool: pool, pub: pub, log: log}
}

func (r *Relay) Run(ctx context.Context) {
	for ctx.Err() == nil {
		for i := 0; i < 16 && ctx.Err() == nil; i++ {
			claim, err := repository.ClaimOutbox(ctx, r.pool, 30*time.Second)
			if err != nil {
				if ctx.Err() == nil {
					r.log.Error("outbox claim failed")
				}
				break
			}
			if claim == nil {
				break
			}
			publishCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = r.pub.Publish(publishCtx, claim.Message)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				delayCtx, stop := context.WithTimeout(ctx, 5*time.Second)
				delayErr := repository.DelayOutbox(delayCtx, r.pool, claim, 30*time.Second)
				stop()
				r.log.Warn("outbox publication failed")
				if delayErr != nil && !errors.Is(delayErr, repository.ErrClaimLost) {
					r.log.Error("outbox retry delay failed")
				}
				continue
			}
			markCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			err = repository.MarkOutbox(markCtx, r.pool, claim)
			stop()
			if err != nil && ctx.Err() == nil {
				r.log.Error("outbox mark failed")
			}
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
