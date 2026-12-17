package billing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

func TestPublicPlayServiceRecoversRTDNAfterStopAndLostReply(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	j, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	offer := Offer{Store: Play, Environment: Production, App: AppSandboxBundle, Product: "premium", BasePlan: "monthly", Interval: Monthly}
	scope := sha256.Sum256([]byte("disposable checked release"))
	revision, err := j.ChangePublicCheckout(ctx, 0, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	const family = "0123456789abcdef0123456789abcdef"
	a, err := j.ReservePublicCheckout(ctx, owner, family, offer, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.authorizePublicCheckout(ctx, j.db, owner, family, a, offer, revision, scope, now); err != nil {
		t.Fatal(err)
	}
	if _, err := j.ChangePublicCheckout(ctx, revision, [sha256.Size]byte{}, false); err != nil {
		t.Fatal(err)
	}
	const token, orderID = "fixture-rtdn-token", "GPA.1234-5678-9012-34567"
	const base = "/androidpublisher/v3/applications/dev.mychef.app/"
	starts, ends := now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339)
	pubAcks, purchaseAcks, publisherReads, orders := 0, 0, 0, 0
	insideOwner, ownerLive, accepted, discovering := false, true, false, false
	pending := "ACKNOWLEDGEMENT_STATE_PENDING"
	completed := "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
	state := pending
	denyOnAckLookup := false
	denyAfterDiscovery := false
	publisher, err := NewPlayProvider(PlayConfig{Package: offer.App, Product: offer.Product,
		MonthlyBasePlan: offer.BasePlan, AnnualBasePlan: "annual", Environment: Production,
		AccessToken: func(context.Context) (string, error) { return "fixture-publisher-token", nil }},
		&http.Client{Transport: playTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "androidpublisher.googleapis.com" || req.Header.Get("Authorization") != "Bearer fixture-publisher-token" {
				t.Fatal("Publisher request left its approved identity")
			}
			switch {
			case req.Method == http.MethodGet && req.URL.Path == base+"purchases/subscriptionsv2/tokens/"+token:
				publisherReads++
				if !discovering && !insideOwner {
					t.Fatal("known purchase lookup escaped the original owner's request fence")
				}
				if denyAfterDiscovery {
					ownerLive = false
				}
				if denyOnAckLookup {
					if period, err := j.Active(ctx, owner, Production, now); err != nil {
						t.Fatal(err)
					} else if period != nil {
						// Deletion wins after the post-commit GET was sent,
						// before the acknowledgement request can be sent.
						ownerLive = false
					}
				}
				return playTestReply(200, fmt.Sprintf(`{"kind":"androidpublisher#subscriptionPurchaseV2",
 "regionCode":"BE","subscriptionState":"SUBSCRIPTION_STATE_ACTIVE","acknowledgementState":%q,
 "externalAccountIdentifiers":{"obfuscatedExternalAccountId":%q},
 "lineItems":[{"productId":"premium","expiryTime":%q,"latestSuccessfulOrderId":%q,
 "autoRenewingPlan":{},"offerDetails":{"basePlanId":"monthly"},"offerPhase":{"basePrice":{}}}]}`,
					state, a.Binding, ends, orderID)), nil
			case req.Method == http.MethodGet && req.URL.Path == base+"orders/"+orderID:
				orders++
				if !insideOwner || !ownerLive {
					t.Fatal("funded order lookup escaped the verified account")
				}
				return playTestReply(200, fmt.Sprintf(`{"orderId":%q,"purchaseToken":%q,"state":"PROCESSED",
 "total":{"currencyCode":"EUR","units":"6","nanos":990000000},
 "lineItems":[{"productId":"premium","total":{"currencyCode":"EUR","units":"6","nanos":990000000},
 "subscriptionDetails":{"basePlanId":"monthly","servicePeriodStartTime":%q,"servicePeriodEndTime":%q,
 "offerPhaseDetails":{"baseDetails":{}}}}]}`, orderID, token, starts, ends)), nil
			case req.Method == http.MethodPost && req.URL.Path == base+"purchases/subscriptions/premium/tokens/"+token+":acknowledge":
				purchaseAcks++
				period, err := j.Active(ctx, owner, Production, now)
				if err != nil || period == nil || !insideOwner || !ownerLive {
					t.Fatal("acknowledgment escaped the durable live-owner grant", err)
				}
				if purchaseAcks == 1 {
					return nil, errors.New("synthetic response lost before store confirmation")
				}
				state, accepted = completed, true
				return playTestReply(204, ""), nil
			default:
				t.Fatal("unapproved Publisher route")
				return nil, ErrStoreUnavailable
			}
		})}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	const pullRoute = "/v1/projects/fixture-project/subscriptions/fixture-app-rtdn"
	eventID := "fixture-public-purchase"
	msg := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(`{"version":"1.0","packageName":"dev.mychef.app",
 "eventTimeMillis":"1794690000000","subscriptionNotification":{"version":"1.0","notificationType":4,"purchaseToken":%q}}`, token)))
	pull, err := NewPlayPull(PlayPullConfig{Package: offer.App, Project: "fixture-project", Subscription: "fixture-app-rtdn",
		AccessToken: func(context.Context) (string, error) { return "fixture-subscription-token", nil }},
		&http.Client{Transport: playTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "pubsub.googleapis.com" || req.Method != http.MethodPost ||
				req.Header.Get("Authorization") != "Bearer fixture-subscription-token" {
				t.Fatal("Pub/Sub request left its approved identity")
			}
			switch req.URL.Path {
			case pullRoute + ":pull":
				return playTestReply(200, fmt.Sprintf(`{"receivedMessages":[{"ackId":"fixture-ack","message":{"messageId":%q,"data":%q}}]}`, eventID, msg)), nil
			case pullRoute + ":acknowledge":
				var encrypted []byte
				err := db.QueryRowContext(ctx, `SELECT ciphertext FROM billing_play_notices WHERE event_id=?`, eventID).Scan(&encrypted)
				retired, retiredErr := retiredPlayToken(ctx, db, Production, playTokenDigest(token))
				if retiredErr != nil || (!retired && (err != nil || bytes.Contains(encrypted, []byte(token)) || len(encrypted) == 0)) {
					t.Fatal("Pub/Sub acknowledgment preceded protected retention", err)
				}
				pubAcks++
				if pubAcks == 1 {
					return nil, errors.New("synthetic Pub/Sub response lost")
				}
				return playTestReply(200, "{}"), nil
			default:
				t.Fatal("unapproved subscription route")
				return nil, ErrStoreUnavailable
			}
		})})
	if err != nil {
		t.Fatal(err)
	}
	withOwner := func(_ context.Context, actual string, commit func() error) error {
		if !ownerLive || actual != owner {
			return ErrPurchaseBinding
		}
		return commit()
	}
	beginOwner := func(_ context.Context, actual string) (func(), error) {
		if !ownerLive || actual != owner || insideOwner {
			return nil, ErrPurchaseBinding
		}
		insideOwner = true
		return func() { insideOwner = false }, nil
	}
	key := sha256.Sum256([]byte("disposable independent inbox key"))
	setup := func() *PlayService {
		t.Helper()
		inbox, err := NewPublicPlayInbox(ctx, j, []Offer{offer}, publisher, key)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewPublicPlayService(ctx, pull, inbox, withOwner, beginOwner,
			func(context.Context) (func(), error) { return func() {}, nil }, nil)
		if err != nil {
			t.Fatal(err)
		}
		return worker
	}
	w := setup()
	if err := publisher.Acknowledge(ctx, token, a.Binding); !errors.Is(err, ErrPurchaseBinding) || publisherReads != 0 {
		t.Fatal("unfenced public acknowledgement reached Publisher", err)
	}
	discovering = true
	denyAfterDiscovery = true
	if n, err := w.pull(ctx); n != 0 || err == nil || ownerLive || orders != 0 || pubAcks != 0 {
		t.Fatalf("deletion after the discovery lookup allowed an order read: %d %v", n, err)
	}
	ownerLive, denyAfterDiscovery = true, false
	if n, err := w.pull(ctx); n != 1 || err == nil || pubAcks != 1 || purchaseAcks != 0 {
		t.Fatalf("unexpected first delivery with lost reply: %d %v", n, err)
	}
	j, err = StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	w = setup()
	reads := publisherReads
	if n, err := w.pull(ctx); n != 1 || err != nil || pubAcks != 2 {
		t.Fatalf("redelivery did not retain the same encrypted notice: %d %v", n, err)
	}
	if publisherReads != reads {
		t.Fatal("an exact durable redelivery repeated Publisher verification")
	}
	discovering = false
	denyOnAckLookup = true
	if batch, err := w.drain(ctx); err != nil || batch.Processed != 1 || ownerLive || purchaseAcks != 0 {
		t.Fatalf("deletion after the store lookup permitted an acknowledgment: %+v %v", batch, err)
	}
	// The rejection fixture never deletes the row. Restore its synthetic
	// admission to exercise a lost real acknowledgement response next.
	ownerLive, denyOnAckLookup = true, false
	now = now.Add(time.Minute)
	if batch, err := w.drain(ctx); err != nil || batch.Processed != 1 || purchaseAcks != 1 {
		t.Fatalf("missing first fenced purchase acknowledgement: %+v %v", batch, err)
	}
	recovered, err := w.Restore(ctx, owner, token, func(commit func() error) error {
		return withOwner(ctx, owner, commit)
	})
	if err != nil || !recovered.ServerCompletionScheduled || recovered.CompleteStoreTransaction || purchaseAcks != 1 {
		t.Fatalf("foreground restore did not delegate to the pending worker: %+v %v", recovered, err)
	}
	inbox, err := NewPublicPlayInbox(ctx, j, []Offer{offer}, publisher, key)
	if err != nil {
		t.Fatal(err)
	}
	proof := WithProviderSubmission(ctx, func(ctx context.Context) (func(), error) { return beginOwner(ctx, owner) })
	unavailable, err := inbox.RestoreWithPublicWorkerUnavailable(proof, owner, token, func(commit func() error) error {
		return withOwner(ctx, owner, commit)
	})
	if !errors.Is(err, ErrStoreUnavailable) || unavailable.CompleteStoreTransaction || unavailable.ServerCompletionScheduled || purchaseAcks != 1 {
		t.Fatalf("unavailable worker delegated a public acknowledgment to the client: %+v %v", unavailable, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE billing_play_polls SET due_ns=0 WHERE binding=?", a.Binding); err != nil {
		t.Fatal(err)
	}
	if _, err := w.known(ctx); err != nil || purchaseAcks != 1 {
		t.Fatal("known polling bypassed the durable retry slot", err)
	}
	j, err = StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	w = setup()
	now = now.Add(2 * time.Minute)
	if _, err := w.drain(ctx); err != nil || purchaseAcks != 2 || !accepted || insideOwner {
		t.Fatalf("the exact held purchase did not recover after restart: sends=%d err=%v", purchaseAcks, err)
	}
	if _, err := w.known(ctx); err != nil || purchaseAcks != 2 {
		t.Fatal("a confirmed store purchase was acknowledged twice", err)
	}
	eventID = "fixture-known-purchase-change"
	reads = publisherReads
	ownerLive = false
	if n, err := w.pull(ctx); n != 0 || err == nil || pubAcks != 2 || publisherReads != reads {
		t.Fatalf("new delivery for a known token ignored its owner fence: %d %v", n, err)
	}
	ownerLive = true
	if n, err := w.pull(ctx); n != 1 || err != nil || pubAcks != 3 || publisherReads != reads+1 {
		t.Fatalf("new delivery for a known token did not use its owner fence: %d %v", n, err)
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE lifecycle_deletions ADD COLUMN operation TEXT"); err != nil {
		t.Fatal(err)
	}
	if err := transaction(ctx, db, func(tx *sql.Tx) error {
		const operation = "fixture-delete-operation"
		if _, err := tx.ExecContext(ctx, `INSERT INTO lifecycle_deletions(incarnation,state,operation) VALUES(?,'prepared',?)`, owner, operation); err != nil {
			return err
		}
		return PurgeForDeletion(ctx, tx, operation, owner)
	}); err != nil {
		t.Fatal(err)
	}
	reads = publisherReads
	if _, err := db.ExecContext(ctx, "UPDATE lifecycle_deletions SET state='committed' WHERE incarnation=?", owner); err != nil {
		t.Fatal(err)
	}
	if n, err := w.pull(ctx); n != 1 || err != nil || pubAcks != 4 || publisherReads != reads {
		t.Fatalf("retired redelivery contacted Publisher or lost disposal: %d %v", n, err)
	}
	var retained int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM billing_play_public_ack_windows").Scan(&retained); err != nil || retained != 0 {
		t.Fatalf("deletion retained acknowledgement operation data: %d %v", retained, err)
	}
}

func TestPlayWorkerRecoversClosedClientAndRetriesAcknowledgement(t *testing.T) {
	db, j, now := fixture(t)
	ctx := t.Context()
	attempt, err := j.Reserve(ctx, owner, Sandbox, Play, Monthly, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Launch(ctx, attempt, now); err != nil {
		t.Fatal(err)
	}
	const token = "fixture-protected-purchase"
	proof := ProviderProof{App: "com.example.fixture", Product: "premium", BasePlan: "monthly", Region: "BE",
		Period: VerifiedPeriod{Store: Play, Environment: Sandbox, Binding: attempt.Binding, Subscription: playTokenDigest(token),
			Transaction: "GPA.1234-5678-9012-34567", Interval: Monthly, StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now}}
	offers := []Offer{{Store: Play, Environment: Sandbox, App: proof.App, Product: proof.Product, BasePlan: proof.BasePlan, Interval: Monthly}}
	key := bytes.Repeat([]byte{7}, 32)
	provider := &pollingVerifier{restoreProvider: restoreProvider{proof: proof}}
	inbox, err := NewPlayInbox(j, Sandbox, offers, provider, key)
	if err != nil {
		t.Fatal(err)
	}
	notice := PlayNotice{ID: "event-completed", Token: token}
	if err := inbox.Retain(ctx, notice, now); err != nil {
		t.Fatal(err)
	}

	clock := now
	var acks, fences int
	deliver := func(ctx context.Context, raw, binding string) error {
		acks++
		persisted, err := j.Active(ctx, owner, Sandbox, clock)
		if err != nil || persisted == nil || persisted.Transaction != proof.Period.Transaction || raw != token || binding != attempt.Binding {
			t.Fatal("acknowledgement preceded the original owner's durable purchase", err)
		}
		if acks == 1 {
			return errors.New("provider diagnostics must not escape")
		}
		return nil
	}
	fence := func(_ context.Context, who string, commit func() error) error {
		if who != owner {
			t.Fatal("purchase escaped its original owner")
		}
		fences++
		return commit()
	}
	runner := PlayReconciler{Inbox: inbox, Acknowledge: deliver, WithLiveOwner: fence, Now: func() time.Time { return clock }}
	stale, err := inbox.claim(ctx, clock)
	if err != nil {
		t.Fatal(err)
	}
	clock = now.Add(time.Minute)
	if err := runner.reconcile(ctx, stale, runner.Now); !errors.Is(err, ErrUnresolved) {
		t.Fatal("expired worker could still apply a purchase", err)
	}
	if p, err := j.Active(ctx, owner, Sandbox, clock); err != nil || p != nil || acks != 0 {
		t.Fatal("expired lease changed entitlement or contacted the store", err)
	}
	if batch, err := runner.RunBatch(ctx); err != nil || batch.Processed != 1 || batch.Failed != 0 || acks != 1 {
		t.Fatal("first acknowledgement error was not durably delayed", batch, err)
	}

	reopened, err := NewPlayInbox(NewJournal(db), Sandbox, offers, provider, key)
	if err != nil {
		t.Fatal(err)
	}
	runner.Inbox = reopened
	if batch, err := runner.RunBatch(ctx); err != nil || batch.Processed != 0 || acks != 1 {
		t.Fatal("restart did not preserve the retry delay", batch, err)
	}
	clock = clock.Add(time.Minute)
	if batch, err := runner.RunBatch(ctx); err != nil || batch.Processed != 1 || acks != 2 || fences < 2 {
		t.Fatal("restart lost the original acknowledgement", batch, err)
	}
	if err := reopened.Retain(ctx, notice, clock); err != nil {
		t.Fatal(err)
	}
	if batch, err := runner.RunBatch(ctx); err != nil || batch.Processed != 0 || acks != 2 {
		t.Fatal("a redelivery re-opened completed work", batch, err)
	}
}

func TestPlayAcknowledgeUsesLiveStateAndDoesNotRepeatCompletedPost(t *testing.T) {
	const app = "com.example.fixture"
	const token = "fixture-token"
	const binding = "5095aae8-27e3-45de-bef1-bf9b179cedcf"
	path := "/androidpublisher/v3/applications/" + app + "/purchases/"
	posts, reads := 0, 0
	state := "ACKNOWLEDGEMENT_STATE_PENDING"
	client := &http.Client{Transport: playTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "androidpublisher.googleapis.com" || r.Header.Get("Authorization") != "Bearer offline-token" {
			t.Fatal("wrong Play destination")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == path+"subscriptionsv2/tokens/"+token:
			reads++
			return playTestReply(200, `{"kind":"androidpublisher#subscriptionPurchaseV2","testPurchase":{},
"regionCode":"BE","subscriptionState":"SUBSCRIPTION_STATE_ACTIVE","acknowledgementState":"`+state+`",
"externalAccountIdentifiers":{"obfuscatedExternalAccountId":"`+binding+`"},
"lineItems":[{"productId":"premium","offerDetails":{"basePlanId":"monthly"},"autoRenewingPlan":{}}]}`), nil
		case r.Method == http.MethodPost && r.URL.Path == path+"subscriptions/premium/tokens/"+token+":acknowledge":
			posts++
			raw, err := io.ReadAll(r.Body)
			if err != nil || string(raw) != "{}" || r.Header.Get("Content-Type") != "application/json" {
				t.Fatal("unexpected acknowledgement body")
			}
			state = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
			return nil, errors.New("fixture lost response after store accepted it")
		default:
			t.Fatal("unexpected store route")
			return nil, ErrStoreUnavailable
		}
	})}
	provider, err := NewPlayProvider(PlayConfig{Package: app, Product: "premium", MonthlyBasePlan: "monthly", AnnualBasePlan: "annual",
		Environment: Sandbox, AccessToken: func(context.Context) (string, error) { return "offline-token", nil }}, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.Acknowledge(t.Context(), token, "a972c014-6973-4c34-b36c-7e5a620ce54b"); !errors.Is(err, ErrPurchaseBinding) || posts != 0 {
		t.Fatal("a different account could acknowledge this purchase", err)
	}
	if err := provider.Acknowledge(t.Context(), token, binding); !errors.Is(err, ErrStoreUnavailable) || posts != 1 {
		t.Fatal("a lost response did not stay unresolved for retry", err)
	}
	if err := provider.Acknowledge(t.Context(), token, binding); err != nil || posts != 1 || reads != 3 {
		t.Fatal("retry failed to recognize the completed acknowledgement", err)
	}
}
