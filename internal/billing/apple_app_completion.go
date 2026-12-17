package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"time"
)

// ReconcileAppSandboxAppleCheckout commits the new app's store proof and
// completion request together. The sandbox worker owns StoreKit completion.
func (j *Journal) ReconcileAppSandboxAppleCheckout(ctx context.Context, owner string, attempt Attempt, offer Offer, opaque string, provider Provider, fence func(func() error) error) (CheckoutResult, error) {
	if fence == nil || attempt.Store != Apple || attempt.Environment != Sandbox || !appSandboxAppleOffer(offer) {
		return CheckoutResult{}, ErrPurchaseBinding
	}
	var completion appleAppCompletion
	result, err := j.reconcileCheckoutWithHook(ctx, owner, attempt, offer, opaque, provider, fence, completion.enqueue)
	return completion.reply(result, err)
}

// RestoreAppSandboxApple applies the same server completion policy to a
// previously paid subscription or a recovered first checkout.
func (j *Journal) RestoreAppSandboxApple(ctx context.Context, owner string, offers []Offer, opaque string, provider RestoreProvider, fence func(func() error) error) (CheckoutResult, error) {
	if fence == nil {
		return CheckoutResult{}, ErrPurchaseBinding
	}
	appOffers := make([]Offer, 0, len(offers))
	for _, offer := range offers {
		if appSandboxAppleOffer(offer) {
			appOffers = append(appOffers, offer)
		}
	}
	if len(appOffers) == 0 {
		return CheckoutResult{}, ErrPurchaseBinding
	}
	var completion appleAppCompletion
	result, err := j.restoreWithHooks(ctx, owner, Apple, Sandbox, appOffers, opaque, provider, fence, nil, completion.enqueue)
	return completion.reply(result, err)
}

func appSandboxAppleOffer(offer Offer) bool {
	return offer.Store == Apple && offer.Environment == Sandbox && offer.App == AppSandboxBundle
}

type appleAppCompletion struct{ scheduled bool }

func (c *appleAppCompletion) reply(result CheckoutResult, err error) (CheckoutResult, error) {
	if err != nil {
		return CheckoutResult{}, err
	}
	return CheckoutResult{ServerCompletionScheduled: result.CompleteStoreTransaction && c.scheduled}, nil
}

func (c *appleAppCompletion) enqueue(ctx context.Context, tx *sql.Tx, period VerifiedPeriod) error {
	if period.Store != Apple || period.Environment != Sandbox ||
		!accountUUID.MatchString(period.Binding) || !appleTransactionID.MatchString(period.Transaction) {
		return ErrPurchaseBinding
	}
	if period.Revoked {
		return nil
	}

	// Retries of the same verified foreground proof reuse the durable work
	// item. Signed Apple notices can converge on the same transaction retry.
	digest := sha256.Sum256([]byte("mychef.apple-sandbox.foreground.v1\x00" + period.Binding + "\x00" + period.Transaction))
	// The internal prefix cannot collide with a signed Apple notification UUID.
	id := "app-foreground-" + hex.EncodeToString(digest[:])
	notice := AppleNotice{Environment: Sandbox, ID: id, Binding: period.Binding, Transaction: period.Transaction}
	if err := enqueueAppleNotice(ctx, tx, notice, time.Now()); err != nil {
		return err
	}
	return tx.QueryRowContext(ctx, `SELECT
 COALESCE(f.confirmed_ns,0)>0 OR (n.state='ready' AND COALESCE(f.attempts,0)<?)
 FROM billing_apple_notices n LEFT JOIN billing_apple_sandbox_finishes f
 ON f.environment=n.environment AND f.store='apple' AND f.proof=n.transaction_id
 WHERE n.environment=? AND n.event_id=? AND n.binding=? AND n.transaction_id=?`,
		appleMaxTries, notice.Environment, notice.ID, notice.Binding, notice.Transaction).Scan(&c.scheduled)
}
