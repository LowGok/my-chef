package billing

import (
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

func TestPublicAppleRefusalPreservesUncertainPurchases(t *testing.T) {
	for _, scenario := range []string{"paid notice arrived", "clock passed deadline", "session changed",
		"no commit", "journal restarted", "replaced challenge", "wrong purpose", "wrong bearer", "wrong permit", "safe refusal"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			db, checkout, actor, offer, key, now := appleCheckoutFixture(t)
			journal := checkout.registry.Journal
			if _, err := journal.ChangePublicCheckout(ctx, 0, checkout.scope, true); err != nil {
				t.Fatal(err)
			}
			prepared, err := checkout.Prepare(ctx, actor, offer, now)
			if err != nil {
				t.Fatal(err)
			}
			nonce, proof := appleCheckoutProof(t, prepared, actor, key, 1, appleLaunchPurpose, checkout.registry.Verifier.Build)
			authorizedAt := now.Add(time.Second)
			at := authorizedAt
			clock := func() time.Time { return at }
			grant, err := checkout.Authorize(ctx, actor, prepared.AttemptID, nonce, proof, liveNativeTestSession, clock)
			if err != nil {
				t.Fatal(err)
			}
			rawPermit, err := base64.RawURLEncoding.DecodeString(grant.Permit)
			if err != nil || len(rawPermit) != 32 {
				t.Fatal("invalid fixture permit", err)
			}
			permit := [32]byte(rawPermit)
			if _, err := journal.ChangePublicCheckout(ctx, 1, [32]byte{}, false); err != nil {
				t.Fatal(err)
			}
			// A genuine native refusal can arrive only after the server permit expires.
			at = authorizedAt.Add(time.Duration(applePublicPermitMillis)*time.Millisecond - time.Nanosecond)
			if _, err := checkout.IssueRefusalChallenge(ctx, actor, prepared.AttemptID, permit, at); !errors.Is(err, ErrUnresolved) {
				t.Fatal("refusal was available before the server cutoff", err)
			}
			at = authorizedAt.Add(time.Duration(applePublicPermitMillis) * time.Millisecond)
			challenge, err := checkout.IssueRefusalChallenge(ctx, actor, prepared.AttemptID, permit, at)
			if err != nil {
				t.Fatal(err)
			}
			rawChallenge, err := base64.RawURLEncoding.DecodeString(challenge.Challenge)
			if err != nil || len(rawChallenge) != 32 {
				t.Fatal("invalid fixture challenge", err)
			}
			nonce = [32]byte(rawChallenge)
			proofNonce := publicAppleRefusalNonce(permit, nonce)
			refusal := prepared
			refusal.Challenge = base64.RawURLEncoding.EncodeToString(proofNonce[:])
			purpose := publicAppleRefusalPurpose
			if scenario == "wrong purpose" {
				purpose = appleLaunchPurpose
			}
			_, proof = appleCheckoutProof(t, refusal, actor, key, 2, purpose, checkout.registry.Verifier.Build)
			fence := func(commit func() error) error {
				switch scenario {
				case "paid notice arrived":
					if err := journal.EnqueueAppleNotice(ctx, AppleNotice{Environment: Production,
						ID: "99887766-5544-4321-8123-4567890abcde", Binding: prepared.Binding, Transaction: "123456"}, at); err != nil {
						t.Fatal(err)
					}
				case "clock passed deadline":
					at = authorizedAt.Add(publicAppleRefusalLifetime)
				case "session changed":
					return ErrPurchaseBinding
				case "no commit":
					return nil
				case "journal restarted":
					restarted, err := StartRuntime(ctx, db)
					if err != nil {
						t.Fatal(err)
					}
					journal = restarted
				case "replaced challenge":
					if _, err := checkout.IssueRefusalChallenge(ctx, actor, prepared.AttemptID, permit, at); err != nil {
						t.Fatal(err)
					}
				}
				return commit()
			}
			originalActor := actor
			presentedPermit := permit
			if scenario == "wrong bearer" {
				actor.Access[0] ^= 1
			}
			if scenario == "wrong permit" {
				presentedPermit[0] ^= 1
			}
			err = checkout.CompleteRefusal(ctx, actor, prepared.AttemptID, presentedPermit, nonce, proof, fence, clock)
			if scenario != "safe refusal" {
				if !errors.Is(err, ErrUnresolved) && !errors.Is(err, ErrPurchaseBinding) {
					t.Fatal("an uncertain attempt was released or failed with a storage error", err)
				}
				outcome, err := journal.PublicCheckoutOutcome(ctx, originalActor.Owner, originalActor.Family, prepared.AttemptID)
				if err != nil || outcome.Attempt.Binding != prepared.Binding {
					t.Fatal("pending verified attempt was lost", err)
				}
				if scenario == "journal restarted" {
					fresh, err := NewPublicAppleCheckout(journal, publicAppleFixtureApp, "3", checkout.revision, checkout.scope)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := fresh.IssueRefusalChallenge(ctx, originalActor, prepared.AttemptID, permit, at); !errors.Is(err, ErrUnresolved) {
						t.Fatal("restart accepted an old permit for refusal", err)
					}
				}
				return
			}
			if err != nil {
				t.Fatal("a proven refusal did not release its own attempt after checkout stopped", err)
			}
			if err := checkout.CompleteRefusal(ctx, actor, prepared.AttemptID, permit, nonce, proof, liveNativeTestSession, clock); !errors.Is(err, ErrUnresolved) {
				t.Fatal("a refusal proof was accepted twice", err)
			}
			if _, err := journal.ChangePublicCheckout(ctx, 2, checkout.scope, true); err != nil {
				t.Fatal(err)
			}
			newCheckout, err := NewPublicAppleCheckout(journal, publicAppleFixtureApp, "3", 3, checkout.scope)
			if err != nil {
				t.Fatal(err)
			}
			next, err := newCheckout.Prepare(ctx, actor, offer, at)
			if err != nil || next.Binding == prepared.Binding {
				t.Fatal("known refusal did not allow a new purchase after checkout reopened", err)
			}
		})
	}
}
