package billing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

const publicAppleFixtureApp = "TEAM000000.dev.mychef.app"

func appleCheckoutFixture(t *testing.T) (*sql.DB, *PublicAppleCheckout, PublicAppleActor, Offer, *ecdsa.PrivateKey, time.Time) {
	t.Helper()
	db, _, now := fixture(t)
	journal, err := StartRuntime(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	scope := sha256.Sum256([]byte("disposable paired launch scope"))
	gate, err := NewPublicAppleCheckout(journal, publicAppleFixtureApp, "3", 1, scope)
	if err != nil {
		t.Fatal(err)
	}
	actor := PublicAppleActor{Owner: owner, Family: "99998888777766665555444433332222",
		Access: sha256.Sum256([]byte("disposable current access credential"))}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	registered := sha256.Sum256(point)
	authority, err := gate.registry.scope(actor.Owner, actor.Family)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO billing_apple_attested_keys
 (incarnation,family,environment,scope,key_id,point,counter) VALUES(?,?,?,?,?,?,0)`,
		actor.Owner, actor.Family, Production, authority[:], registered[:], point); err != nil {
		t.Fatal(err)
	}
	offer := Offer{Store: Apple, Environment: Production, App: AppSandboxBundle, Product: "sample.monthly", Interval: Monthly}
	return db, gate, actor, offer, key, now
}

func appleCheckoutProof(t *testing.T, item PublicApplePreparation, actor PublicAppleActor, key *ecdsa.PrivateKey,
	counter uint32, purpose string, build AppleAttestBuildPolicy) ([32]byte, []byte) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(item.Challenge)
	if err != nil || len(raw) != 32 {
		t.Fatal("invalid fixture challenge", err)
	}
	nonce := [32]byte(raw)
	claim := NativeCancellation{Attempt: Attempt{ID: item.AttemptID, Binding: item.Binding, Environment: Production,
		Interval: item.Interval, Store: Apple}, Owner: actor.Owner, Family: actor.Family, Challenge: nonce}
	proof := fixtureAppleAssertionFor(t, key, publicAppleFixtureApp, claim, counter, purpose, build)
	return nonce, proof
}

const appleLaunchPurpose = "mychef.storekit.launch.v1"

func TestPublicAppleCheckoutRequiresExactSessionBuildAndPurpose(t *testing.T) {
	db, gate, actor, offer, key, now := appleCheckoutFixture(t)
	ctx := t.Context()
	j := gate.registry.Journal
	if _, err := gate.Prepare(ctx, actor, offer, now); !errors.Is(err, ErrUnresolved) {
		t.Fatal("default checkout prepared a launch", err)
	}
	if _, err := j.ChangePublicCheckout(ctx, 0, gate.scope, true); err != nil {
		t.Fatal(err)
	}
	missing := actor
	missing.Family = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := gate.Prepare(ctx, missing, offer, now); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatal("unenrolled session reserved checkout", err)
	}
	first, err := gate.Prepare(ctx, actor, offer, now)
	if err != nil {
		t.Fatal(err)
	}
	if first.ExpiresAt.Sub(now) != applePublicChallengeLifetime || first.Product != offer.Product {
		t.Fatal("prepared wrong Apple terms or challenge duration")
	}
	next, err := gate.Prepare(ctx, actor, offer, now.Add(time.Second))
	if err != nil || next.AttemptID != first.AttemptID || next.Challenge == first.Challenge {
		t.Fatal("retry must retain the attempt and replace its unused challenge", err)
	}
	build := gate.registry.Verifier.Build
	wrongBuild := build
	wrongBuild.Version = "2"
	wrongCategory := build
	wrongCategory.Category = 2
	foreign := actor
	foreign.Access[0] ^= 1
	when := func() time.Time { return now.Add(time.Minute) }
	for _, scenario := range []struct {
		name, purpose string
		actor         PublicAppleActor
		item          PublicApplePreparation
		build         AppleAttestBuildPolicy
		want          error
	}{
		{"replaced challenge", appleLaunchPurpose, actor, first, build, ErrUnresolved},
		{"different access token", appleLaunchPurpose, foreign, next, build, ErrUnresolved},
		{"different key family", appleLaunchPurpose, missing, next, build, ErrUnresolved},
		{"old build", appleLaunchPurpose, actor, next, wrongBuild, ErrPurchaseBinding},
		{"TestFlight launch", appleLaunchPurpose, actor, next, wrongCategory, ErrPurchaseBinding},
		{"refusal purpose", "mychef.storekit.cancel.v1", actor, next, build, ErrPurchaseBinding},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			nonce, proof := appleCheckoutProof(t, scenario.item, actor, key, 1, scenario.purpose, scenario.build)
			if _, err := gate.Authorize(ctx, scenario.actor, next.AttemptID, nonce, proof, liveNativeTestSession, when); !errors.Is(err, scenario.want) {
				t.Fatal("unexpected proof decision", err)
			}
		})
	}
	nonce, proof := appleCheckoutProof(t, next, actor, key, 1, appleLaunchPurpose, build)
	grant, err := gate.Authorize(ctx, actor, next.AttemptID, nonce, proof, liveNativeTestSession, when)
	if err != nil || grant.Millis != 5000 {
		t.Fatal("approved launch did not issue one bounded permit", err)
	}
	permit, err := base64.RawURLEncoding.DecodeString(grant.Permit)
	if err != nil || len(permit) != 32 {
		t.Fatal("invalid issued permit encoding", err)
	}
	expected := gate.permitDigest(actor, [32]byte(permit))
	var saved []byte
	if err := db.QueryRowContext(ctx, `SELECT permit_digest FROM billing_public_apple_permits WHERE attempt=?`,
		next.AttemptID).Scan(&saved); err != nil || len(saved) != 32 || [32]byte(saved) != expected {
		t.Fatal("the permit was not stored by digest", err)
	}
	if _, err := gate.Authorize(ctx, actor, next.AttemptID, nonce, proof, liveNativeTestSession, when); !errors.Is(err, ErrUnresolved) {
		t.Fatal("permit replay", err)
	}
	if _, err := j.ChangePublicCheckout(ctx, 1, [32]byte{}, false); err != nil {
		t.Fatal(err)
	}
	restarted, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	result, err := restarted.PublicCheckoutOutcome(ctx, actor.Owner, actor.Family, next.AttemptID)
	if err != nil || result.Offer != offer || result.Attempt.Binding != next.Binding {
		t.Fatal("the approved purchase was lost after checkout stopped and restarted", err)
	}
	period := VerifiedPeriod{Store: Apple, Environment: Production, Binding: result.Attempt.Binding,
		Subscription: "fixture-apple-unattended-purchase", Transaction: "fixture-post-restart-period", Interval: Monthly,
		StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now.Add(time.Minute)}
	provider := fakeProvider{proof: ProviderProof{App: offer.App, Product: offer.Product, Region: "BEL", Period: period}}
	if completion, err := restarted.ReconcileCheckout(ctx, actor.Owner, result.Attempt, result.Offer, "fixture-receipt", provider); err != nil ||
		!completion.CompleteStoreTransaction {
		t.Fatal("a provider-confirmed purchase did not reconcile after withdrawal", err)
	}
}

func TestPublicAppleCheckoutRefusesStopExpiryAndSkippedCommit(t *testing.T) {
	for _, stage := range []string{"stop", "expiry", "no live write"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			db, gate, actor, offer, key, now := appleCheckoutFixture(t)
			j := gate.registry.Journal
			if _, err := j.ChangePublicCheckout(ctx, 0, gate.scope, true); err != nil {
				t.Fatal(err)
			}
			item, err := gate.Prepare(ctx, actor, offer, now)
			if err != nil {
				t.Fatal(err)
			}
			nonce, proof := appleCheckoutProof(t, item, actor, key, 1, appleLaunchPurpose, gate.registry.Verifier.Build)
			at := now.Add(time.Second)
			fence := func(commit func() error) error {
				switch stage {
				case "stop":
					if _, err := j.ChangePublicCheckout(ctx, 1, [32]byte{}, false); err != nil {
						return err
					}
				case "expiry":
					at = item.ExpiresAt
				case "no live write":
					return nil
				}
				return commit()
			}
			grant, err := gate.Authorize(ctx, actor, item.AttemptID, nonce, proof, fence, func() time.Time { return at })
			if !errors.Is(err, ErrUnresolved) || grant.Permit != "" {
				t.Fatal("a stopped or uncommitted attempt received authority", err)
			}
			var permitCount int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM billing_public_apple_permits`).Scan(&permitCount); err != nil || permitCount != 0 {
				t.Fatal("refusal wrote durable launch authority", err)
			}
			if _, err := j.PublicCheckoutOutcome(ctx, actor.Owner, actor.Family, item.AttemptID); !errors.Is(err, ErrPurchaseBinding) {
				t.Fatal("an unused challenge became a recoverable charge", err)
			}
		})
	}
}

func TestPublicAppleCheckoutRejectsIncompleteJournalBeforeRuntimeWrites(t *testing.T) {
	for _, test := range []struct {
		name, replaceSQL string
	}{
		{
			name: "missing challenge columns",
			replaceSQL: `DROP TABLE billing_public_apple_launch_challenges;
CREATE TABLE billing_public_apple_launch_challenges(attempt TEXT PRIMARY KEY NOT NULL) STRICT`,
		},
		{
			name: "missing challenge conflict target",
			replaceSQL: `DROP TABLE billing_public_apple_launch_challenges;
CREATE TABLE billing_public_apple_launch_challenges(
 attempt TEXT NOT NULL, installation BLOB NOT NULL, digest BLOB NOT NULL,
 issued_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL
) STRICT`,
		},
		{
			name: "missing permit columns",
			replaceSQL: `DROP TABLE billing_public_apple_permits;
CREATE TABLE billing_public_apple_permits(attempt TEXT PRIMARY KEY NOT NULL) STRICT`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, checkout, _, _, _, _ := appleCheckoutFixture(t)
			ctx := t.Context()
			if _, err := db.ExecContext(ctx, test.replaceSQL); err != nil {
				t.Fatal(err)
			}
			if err := CheckRuntimeStorage(ctx, db); !errors.Is(err, ErrStoreUnavailable) {
				t.Errorf("restore preflight accepted incomplete checkout schema: %v", err)
			}
			if err := Migrate(ctx, db); !errors.Is(err, ErrStoreUnavailable) {
				t.Errorf("migration accepted incomplete checkout schema: %v", err)
			}
			if _, err := StartRuntime(ctx, db); !errors.Is(err, ErrStoreUnavailable) {
				t.Errorf("startup accepted incomplete checkout schema: %v", err)
			}
			if err := checkout.registry.Journal.CurrentRuntime(ctx); err != nil {
				t.Fatal("preflight or failed startup changed the active generation", err)
			}
		})
	}
}
