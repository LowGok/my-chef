package billing

import (
	"context"
	"database/sql"
	"time"
)

type playCompletionMode int

const (
	playClientCompletion playCompletionMode = iota
	playWorkerCompletion
	playWorkerUnavailable
)

type playForegroundCompletion struct {
	scheduled bool
	managed   bool
}

func (i *PlayInbox) foregroundReply(result CheckoutResult, completion playForegroundCompletion) CheckoutResult {
	if i.appSandbox || completion.managed {
		return CheckoutResult{ServerCompletionScheduled: result.CompleteStoreTransaction && completion.scheduled}
	}
	return result
}

func (i *PlayInbox) rememberForeground(token string, completion *playForegroundCompletion) journalPeriodHook {
	remember := i.remember(token)
	if !i.appSandbox && i.completionMode == playClientCompletion {
		return remember
	}
	return func(ctx context.Context, tx *sql.Tx, period VerifiedPeriod) error {
		if err := remember(ctx, tx, period); err != nil {
			return err
		}
		if i.completionMode != playClientCompletion {
			// A legacy funded purchase keeps its existing client recovery
			// authority. Public checkout attempts belong to this worker.
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_attempts a
 WHERE a.binding=? AND a.environment=? AND a.store='play'`+publicPlayAttempt+`)`,
				period.Binding, period.Environment).Scan(&completion.managed); err != nil {
				return err
			}
			if !completion.managed {
				return nil
			}
			if i.completionMode == playWorkerUnavailable {
				return ErrStoreUnavailable
			}
		}
		if period.Revoked {
			return nil
		}
		// Play acknowledges the purchase token, so renewals and foreground
		// retries share one item. The slash is outside the Pub/Sub ID alphabet.
		notice := PlayNotice{ID: "app-foreground/" + period.Subscription, Token: token}
		if err := i.recordNotice(ctx, tx, notice, period.Binding, period.Subscription, time.Now(), "ready"); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT state IN ('ready','done') FROM billing_play_notices
 WHERE environment=? AND event_id=? AND binding=? AND token_digest=?`,
			i.env, notice.ID, period.Binding, period.Subscription).Scan(&completion.scheduled)
	}
}
