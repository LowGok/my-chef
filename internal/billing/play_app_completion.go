package billing

import (
	"context"
	"database/sql"
	"time"
)

func (i *PlayInbox) foregroundReply(result CheckoutResult, scheduled bool) CheckoutResult {
	if i.appSandbox {
		return CheckoutResult{ServerCompletionScheduled: result.CompleteStoreTransaction && scheduled}
	}
	return result
}

func (i *PlayInbox) rememberForeground(token string, scheduled *bool) journalPeriodHook {
	remember := i.remember(token)
	if !i.appSandbox {
		return remember
	}
	return func(ctx context.Context, tx *sql.Tx, period VerifiedPeriod) error {
		if err := remember(ctx, tx, period); err != nil {
			return err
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
			i.env, notice.ID, period.Binding, period.Subscription).Scan(scheduled)
	}
}
