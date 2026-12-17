package billing

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWithdrawnSandboxWorkerCannotRetainPlayCancellation(t *testing.T) {
	db, j, now := fixture(t)
	attempt, err := j.Reserve(t.Context(), owner, Sandbox, Play, Monthly, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Launch(t.Context(), attempt, now); err != nil {
		t.Fatal(err)
	}
	const token = "offline-play-ack"
	offer := Offer{Store: Play, Environment: Sandbox, App: AppSandboxBundle, Product: "fixture-monthly", BasePlan: "monthly", Interval: Monthly}
	started, respond := make(chan struct{}), make(chan struct{})
	var late atomic.Bool
	provider := retentionPlayVerifier(func() error {
		pending := &playSignup{offer: offer, binding: attempt.Binding, digest: playTokenDigest(token), observed: now}
		if late.Load() {
			pending.cancelled = true
			close(started)
			<-respond
		}
		return pending
	})
	inbox, err := NewPlayInbox(j, Sandbox, []Offer{offer}, provider, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inbox.ReconcileCheckout(t.Context(), owner, attempt, offer, token, func(write func() error) error {
		return write()
	}); err != nil {
		t.Fatal(err)
	}
	var withdrawn atomic.Bool
	ctx := WithWorkerRetention(t.Context(), owner, func(_ context.Context, expected string, commit func() error) error {
		if expected != owner || withdrawn.Load() {
			return ErrPurchaseBinding
		}
		return commit()
	})
	late.Store(true)
	result := make(chan error, 1)
	go func() { result <- inbox.Retain(ctx, PlayNotice{ID: "offline-cancelled", Token: token}, now) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Error("worker did not request proof")
	}
	withdrawn.Store(true)
	close(respond)
	if err := <-result; !errors.Is(err, ErrPurchaseBinding) {
		t.Errorf("late cancellation was not refused: %v", err)
	}
	var state string
	var polls int
	err = db.QueryRowContext(ctx, `SELECT state,(SELECT count(*) FROM billing_play_polls)
	FROM billing_attempts WHERE id=?`, attempt.ID).Scan(&state, &polls)
	if err != nil || state != "launched" || polls != 1 {
		t.Fatalf("late Play response changed protected state: state=%s polls=%d error=%v", state, polls, err)
	}
}

type retentionPlayVerifier func() error

func (v retentionPlayVerifier) Verify(context.Context, string) (ProviderProof, error) {
	return ProviderProof{}, v()
}

func (v retentionPlayVerifier) VerifyExisting(context.Context, string) (ProviderProof, error) {
	return ProviderProof{}, v()
}

func TestWithdrawnSandboxWorkerCannotAdvanceAppleHistory(t *testing.T) {
	db, j, now := fixture(t)
	roots, _, key := appleChainFixture(t, now, true)
	started, respond := make(chan struct{}), make(chan struct{})
	provider, err := NewAppleProvider(AppleConfig{BundleID: AppSandboxBundle, GroupID: "group-1", Environment: Sandbox,
		Issuer: "00000000-0000-0000-0000-000000000001", KeyID: "ABCDEFGHIJ", Key: key, Roots: roots,
		Products: map[string]Interval{"fixture-monthly": Monthly, "fixture-annual": Annual}},
		&http.Client{Transport: appleTransport(func(*http.Request) (*http.Response, error) {
			close(started)
			<-respond
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"hasMore":false,"notificationHistory":[]}`))}, nil
		})}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	var withdrawn atomic.Bool
	ctx := WithWorkerRetention(t.Context(), owner, func(_ context.Context, expected string, commit func() error) error {
		if expected != owner || withdrawn.Load() {
			return ErrPurchaseBinding
		}
		return commit()
	})
	result := make(chan error, 1)
	go func() { result <- provider.SyncNotificationHistory(ctx, j) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Error("worker did not request history")
	}
	var before int64
	if err := db.QueryRowContext(ctx, "SELECT through_ms FROM billing_apple_history WHERE app=?", AppSandboxBundle).Scan(&before); err != nil {
		t.Error(err)
	}
	withdrawn.Store(true)
	close(respond)
	if err := <-result; !errors.Is(err, ErrPurchaseBinding) {
		t.Errorf("late history page was not refused: %v", err)
	}
	var after int64
	var notices int
	err = db.QueryRowContext(ctx, `SELECT through_ms,(SELECT count(*) FROM billing_apple_notices)
	FROM billing_apple_history WHERE app=?`, AppSandboxBundle).Scan(&after, &notices)
	if err != nil || before != after || notices != 0 {
		t.Fatalf("late Apple response advanced its cursor or queued events: before=%d after=%d notices=%d error=%v", before, after, notices, err)
	}
}

func TestSandboxWorkerOnlyClaimsAndSettlesApprovedOwner(t *testing.T) {
	for _, shop := range []Store{Apple, Play} {
		t.Run(string(shop), func(t *testing.T) {
			db, j, now := fixture(t)
			offer := Offer{Store: shop, Environment: Sandbox, App: AppSandboxBundle, Product: "fixture-monthly", Interval: Monthly}
			if shop == Play {
				offer.BasePlan = "monthly"
			}
			const foreign = "5432167890abcdef1234567890abcdef"
			var requests []string
			provider := scopedWorkerProof(func(proof string) { requests = append(requests, proof) })
			inbox, err := NewPlayInbox(j, Sandbox, []Offer{offer}, provider, bytes.Repeat([]byte{7}, 32))
			if shop == Play && err != nil {
				t.Fatal(err)
			}
			var foreignBinding string
			for i, who := range []string{foreign, owner} {
				due := now.Add(-time.Hour)
				attempt, err := j.Reserve(t.Context(), who, Sandbox, shop, Monthly, due)
				if err != nil {
					t.Fatal(err)
				}
				if err := j.Launch(t.Context(), attempt, due); err != nil {
					t.Fatal(err)
				}
				if who == foreign {
					foreignBinding = attempt.Binding
				}
				if shop == Apple {
					event := []string{"eedd0011-5544-4321-8123-4567890abc01", "eedd0011-5544-4321-8123-4567890abc02"}[i]
					ref := []string{"101", "102"}[i]
					if err := j.EnqueueAppleNotice(t.Context(), AppleNotice{Environment: Sandbox, ID: event, Binding: attempt.Binding, Transaction: ref}, due); err != nil {
						t.Fatal(err)
					}
					if _, err := db.ExecContext(t.Context(), `INSERT INTO billing_subscriptions(environment,store,subscription,binding,incarnation)
 VALUES('sandbox','apple',?,?,?)`, ref, attempt.Binding, who); err != nil {
						t.Fatal(err)
					}
					if _, err := db.ExecContext(t.Context(), `INSERT INTO billing_apple_polls(environment,binding,due_ns)
 VALUES('sandbox',?,?)`, attempt.Binding, timeNS(due)); err != nil {
						t.Fatal(err)
					}
				} else {
					token := []string{"foreign-play-fixture", "approved-play-fixture"}[i]
					if err := transaction(t.Context(), db, func(tx *sql.Tx) error {
						digest := playTokenDigest(token)
						if err := inbox.recordNotice(t.Context(), tx, PlayNotice{ID: token, Token: token}, attempt.Binding, digest, due, "ready"); err != nil {
							return err
						}
						return inbox.savePoll(t.Context(), tx, attempt.Binding, digest, token, due)
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			fence := func(_ context.Context, who string, commit func() error) error {
				if who != owner {
					return ErrPurchaseBinding
				}
				return commit()
			}
			ctx := WithWorkerRetention(t.Context(), owner, fence)
			var drain, poll func(context.Context) (ReconcileBatch, error)
			want := "102"
			table := "apple"
			if shop == Apple {
				worker := AppleReconciler{Journal: j, Environment: Sandbox, Offers: []Offer{offer},
					Provider: provider, Now: func() time.Time { return now }, WithLiveOwner: fence}
				drain, poll = worker.RunBatch, worker.PollKnown
			} else {
				want = "approved-play-fixture"
				table = "play"
				worker := PlayReconciler{Inbox: inbox, WithLiveOwner: fence,
					Now: func() time.Time { return now }, Acknowledge: func(context.Context, string, string) error {
						t.Error("unverified fixture was acknowledged")
						return ErrPurchaseBinding
					}}
				drain, poll = worker.RunBatch, worker.PollKnown
			}
			for _, run := range []func(context.Context) (ReconcileBatch, error){drain, poll} {
				if batch, err := run(ctx); err != nil || batch.Processed != 1 {
					t.Errorf("worker visited %d rows, want one: %v", batch.Processed, err)
				}
			}
			if len(requests) != 2 || requests[0] != want || requests[1] != want {
				t.Errorf("queries did not stay on the approved owner: %v", requests)
			}
			var lease, pollLease string
			var attempts, failures int
			if err := db.QueryRowContext(ctx, `SELECT attempts,lease FROM billing_`+table+`_notices WHERE binding=?`, foreignBinding).
				Scan(&attempts, &lease); err != nil || attempts != 0 || lease != "" {
				t.Errorf("foreign notice changed: attempts=%d leased=%t err=%v", attempts, lease != "", err)
			}
			if err := db.QueryRowContext(ctx, `SELECT failures,lease FROM billing_`+table+`_polls WHERE binding=?`, foreignBinding).
				Scan(&failures, &pollLease); err != nil || failures != 0 || pollLease != "" {
				t.Errorf("foreign poll changed: failures=%d leased=%t err=%v", failures, pollLease != "", err)
			}
		})
	}
}

type scopedWorkerProof func(string)

func (v scopedWorkerProof) Verify(_ context.Context, receipt string) (ProviderProof, error) {
	v(receipt)
	return ProviderProof{}, ErrStoreUnavailable
}

func (v scopedWorkerProof) VerifyExisting(ctx context.Context, receipt string) (ProviderProof, error) {
	return v.Verify(ctx, receipt)
}

func (v scopedWorkerProof) currentApplePeriod(ctx context.Context, lineage, _ string) (ProviderProof, error) {
	return v.Verify(ctx, lineage)
}
