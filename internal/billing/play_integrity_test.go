package billing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

func TestPublicPlayLaunchRequiresAndConsumesExactIntegrityProof(t *testing.T) {
	for _, mode := range []string{"commit", "stop-at-commit", "stop-before-decode"} {
		t.Run(mode, func(t *testing.T) {
			stop := mode == "stop-at-commit"
			db, _, now := fixture(t)
			base := t.Context()
			ctx := WithProviderSubmission(base, func(context.Context) (func(), error) { return func() {}, nil })
			j, err := StartRuntime(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			offer := Offer{Store: Play, Environment: Production, App: AppSandboxBundle, Product: "premium", BasePlan: "monthly", Interval: Monthly}
			scope := sha256.Sum256([]byte("disposable verified release"))
			revision, err := j.ChangePublicCheckout(ctx, 0, scope, true)
			if err != nil {
				t.Fatal(err)
			}
			const family = "0123456789abcdef0123456789abcdef"
			a, err := j.ReservePublicCheckout(ctx, owner, family, offer, revision, scope, now)
			if err != nil {
				t.Fatal(err)
			}
			request := PublicPlayLaunchRequest{Attempt: a, Offer: offer, Owner: owner, Family: family,
				Session: sha256.Sum256([]byte("disposable same-session proof")), Revision: revision, Scope: scope}
			const code = 55
			certificate := sha256.Sum256([]byte("disposable approved artifact"))
			hash, certificateDigest := "", base64.RawURLEncoding.EncodeToString(certificate[:])
			packageName, verdict, version := offer.App, "PLAY_RECOGNIZED", "55"
			timestampAt := now
			calls := 0
			expireDuringDecode := false
			config := PlayIntegrityConfig{
				Package: offer.App, VersionCode: code, Certificates: [][32]byte{certificate}, Scope: scope,
				AccessToken: func(context.Context) (string, error) { return "fixture-integrity-scope", nil },
			}
			client := &http.Client{Transport: playTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				raw, err := io.ReadAll(req.Body)
				if err != nil || req.Method != http.MethodPost ||
					req.URL.String() != "https://playintegrity.googleapis.com/v1/dev.mychef.app:decodeIntegrityToken" ||
					req.Header.Get("Authorization") != "Bearer fixture-integrity-scope" ||
					string(raw) != `{"integrity_token":"fixture-standard-token"}` {
					t.Fatal("unexpected integrity decoder request")
				}
				result, err := json.Marshal(map[string]any{"tokenPayloadExternal": map[string]any{
					"requestDetails": map[string]any{"requestPackageName": packageName, "requestHash": hash,
						"timestampMillis": fmt.Sprint(timestampAt.UnixMilli())},
					"appIntegrity": map[string]any{"packageName": offer.App, "appRecognitionVerdict": verdict,
						"certificateSha256Digest": []string{certificateDigest}, "versionCode": version},
				}})
				if err != nil {
					t.Fatal(err)
				}
				if expireDuringDecode {
					now = now.Add(playLaunchChallengeLifetime)
				}
				return playTestReply(200, string(result)), nil
			})}
			v, err := NewPlayIntegrityVerifier(config, client)
			if err != nil {
				t.Fatal(err)
			}
			f := playRegistryAuthority(t, now, v)
			id, key := enrollPlayRegistryFixture(t, j, f, PlayInstallationSession{Owner: request.Owner, Family: request.Family, Access: request.Session}, now)
			issue := func() PlayLaunchChallenge {
				t.Helper()
				c, err := j.IssuePublicPlayLaunchChallenge(ctx, request, v, now)
				if err != nil || !c.ExpiresAt.After(now) {
					t.Fatal("could not issue launch challenge", err)
				}
				return c
			}
			old := issue()
			current := issue()
			hash = current.RequestHash
			if old.RequestHash == hash {
				t.Fatal("challenge replacement reused the same digest")
			}
			allow := func(commit func() error) error { return commit() }
			sign := func(req PublicPlayLaunchRequest, challenge string, key *ecdsa.PrivateKey) []byte {
				t.Helper()
				digest, ok := decodePlayIntegrityDigest(challenge)
				if !ok {
					t.Fatal("invalid fixture challenge")
				}
				return androidInstallationFixtureSign(t, key, PlayInstallationProof{
					Action: PlayInstallationLaunch, Installation: id, Scope: req.Scope, Challenge: digest, Session: req.Session,
					Owner: req.Owner, Family: req.Family, Attempt: req.Attempt.ID, Binding: req.Attempt.Binding,
					Environment: req.Offer.Environment, Product: req.Offer.Product, BasePlan: req.Offer.BasePlan, Interval: req.Offer.Interval,
				})
			}
			var permit PublicPlayGrant
			prove := func(req PublicPlayLaunchRequest, challenge, token string, session func(func() error) error) error {
				result, err := j.AuthorizePublicPlayLaunch(ctx, req, challenge, token, sign(req, challenge, key), f.verifier, f.status,
					session, func() time.Time { return now })
				if err == nil {
					permit = result
				}
				return err
			}
			replacement, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := j.AuthorizePublicPlayLaunch(ctx, request, hash, "fixture-standard-token", sign(request, hash, replacement),
				f.verifier, f.status, allow, func() time.Time { return now }); err == nil || calls != 0 {
				t.Fatal("a replacement key reached store authority", err)
			}
			swapped := request
			swapped.Session = sha256.Sum256([]byte("a different session of the same family"))
			for _, bad := range []struct {
				req         PublicPlayLaunchRequest
				hash, token string
			}{
				{request, old.RequestHash, "fixture-standard-token"},
				{request, hash, ""},
				{swapped, hash, "fixture-standard-token"},
			} {
				if err := prove(bad.req, bad.hash, bad.token, allow); err == nil || calls != 0 {
					t.Fatal("missing or foreign challenge contacted Google", err)
				}
			}
			for _, altered := range []PlayIntegrityConfig{
				{Package: config.Package, VersionCode: code + 1, Certificates: config.Certificates,
					Scope: scope, AccessToken: config.AccessToken},
				{Package: config.Package, VersionCode: code, Certificates: [][32]byte{sha256.Sum256([]byte("other signer"))},
					Scope: scope, AccessToken: config.AccessToken},
			} {
				other, err := NewPlayIntegrityVerifier(altered, client)
				if err != nil {
					t.Fatal(err)
				}
				changed := &AndroidKeyAttestationVerifier{play: other, roots: f.verifier.roots}
				_, err = j.AuthorizePublicPlayLaunch(ctx, request, hash, "fixture-standard-token", sign(request, hash, key),
					changed, f.status, allow, func() time.Time { return now })
				if !errors.Is(err, ErrPurchaseBinding) || calls != 0 {
					t.Fatal("changed build authority accepted the existing challenge", err)
				}
			}
			assertProviderFails := func() {
				t.Helper()
				if err := prove(request, current.RequestHash, "fixture-standard-token", allow); !errors.Is(err, ErrPurchaseBinding) {
					t.Fatal("unexpected decoder verdict result", err)
				}
			}
			stale := timestampAt
			timestampAt = stale.Add(-time.Millisecond)
			assertProviderFails()
			timestampAt = stale
			version = "56"
			assertProviderFails()
			version, verdict = "55", "UNEVALUATED"
			assertProviderFails()
			verdict, packageName = "PLAY_RECOGNIZED", "example.other"
			assertProviderFails()
			packageName = offer.App
			badSigner := sha256.Sum256([]byte("different signing certificate"))
			certificateDigest = base64.RawURLEncoding.EncodeToString(badSigner[:])
			assertProviderFails()
			certificateDigest = base64.URLEncoding.EncodeToString(certificate[:])
			hash = old.RequestHash
			assertProviderFails()
			hash = current.RequestHash
			expireDuringDecode = true
			assertProviderFails()
			expireDuringDecode = false
			current = issue()
			hash, timestampAt = current.RequestHash, now
			if mode == "stop-before-decode" {
				before := calls
				for _, refused := range []struct {
					context context.Context
					label   string
				}{
					{base, "an absent submission fence"},
					{WithProviderSubmission(base, func(context.Context) (func(), error) {
						return nil, ErrPurchaseBinding
					}), "a stale session at submission"},
					{WithProviderSubmission(base, func(context.Context) (func(), error) {
						if _, err := j.ChangePublicCheckout(base, revision, [32]byte{}, false); err != nil {
							t.Fatal(err)
						}
						return func() {}, nil
					}), "checkout stopped at submission"},
				} {
					result, err := j.AuthorizePublicPlayLaunch(refused.context, request, hash, "fixture-standard-token", sign(request, hash, key),
						f.verifier, f.status, allow, func() time.Time { return now })
					if err == nil || result != (PublicPlayGrant{}) || calls != before {
						t.Errorf("%s reached Play or issued a permit: %v", refused.label, err)
					}
					before = calls
				}
				return
			}
			if err := prove(request, hash, "fixture-standard-token", func(func() error) error { return nil }); !errors.Is(err, ErrUnresolved) {
				t.Fatal("proof was accepted without the live session commit", err)
			}
			fence := func(commit func() error) error {
				if stop {
					if _, err := j.ChangePublicCheckout(ctx, revision, [sha256.Size]byte{}, false); err != nil {
						return err
					}
				} else {
					// Both calls reach the decoder before either obtains the
					// final writer. The other call wins while this one waits.
					if err := prove(request, hash, "fixture-standard-token", allow); err != nil {
						t.Fatal("the first writer did not consume the challenge", err)
					}
				}
				return commit()
			}
			if err := prove(request, hash, "fixture-standard-token", fence); !errors.Is(err, ErrUnresolved) {
				t.Fatal("unexpected result across the final checkout cutoff", err)
			}
			if _, err := j.PublicCheckoutOutcome(ctx, owner, family, a.ID); stop == (err == nil) {
				t.Fatal("unexpected durable authorization", err)
			}
			if stop {
				if permit != (PublicPlayGrant{}) {
					t.Fatal("checkout stop still issued a permit")
				}
			} else {
				raw, err := hex.DecodeString(permit.Permit)
				if err != nil || len(raw) != 32 || permit.Millis != 5000 {
					t.Fatal("wrong native permit wire form", err)
				}
				var stored []byte
				err = db.QueryRowContext(ctx, "SELECT permit_digest FROM billing_public_play_permits WHERE attempt=?", request.Attempt.ID).Scan(&stored)
				if err != nil || len(stored) != 32 || [32]byte(stored) != sha256.Sum256(raw) {
					t.Fatal("the permit did not bind to committed state", err)
				}
			}
			before := calls
			if err := prove(request, hash, "fixture-standard-token", allow); err == nil || calls != before {
				t.Fatal("consumed or invalidated challenge was accepted", err)
			}
			if !stop {
				exercisePublicPlayRefusal(t, j, request, f, key, replacement, id, permit.Permit, now)
			}
		})
	}
}

func TestPublicPlayPreparationCommitsOnlyWithChallenge(t *testing.T) {
	db, _, now := fixture(t)
	ctx := t.Context()
	j, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	scope := sha256.Sum256([]byte("disposable checked release"))
	v, err := NewPlayIntegrityVerifier(PlayIntegrityConfig{
		Package: AppSandboxBundle, VersionCode: 23, Scope: scope,
		Certificates: [][32]byte{sha256.Sum256([]byte("fixture cert"))},
		AccessToken: func(context.Context) (string, error) {
			t.Error("prepare must never request provider authority")
			return "", ErrStoreUnavailable
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const family = "0123456789abcdef0123456789abcdef"
	offer := Offer{Store: Play, Environment: Production, App: AppSandboxBundle, Product: "premium", BasePlan: "monthly", Interval: Monthly}
	session := sha256.Sum256([]byte("fixture native access"))
	prepare := func(family string) (PublicPlayPreparation, error) {
		return j.PreparePublicPlayCheckout(ctx, owner, family, session, offer, 1, v, now)
	}
	assertEmpty := func() {
		t.Helper()
		var count int
		err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM billing_attempts)
		 + (SELECT count(*) FROM billing_public_checkout_attempts) + (SELECT count(*) FROM billing_public_play_launch_challenges)`).Scan(&count)
		if err != nil || count != 0 {
			t.Fatalf("unexpected persisted checkout state %d: %v", count, err)
		}
	}
	if _, err := prepare(family); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("disabled gate returned %v", err)
	}
	assertEmpty()
	if _, err := j.ChangePublicCheckout(ctx, 0, scope, true); err != nil {
		t.Fatal(err)
	}
	if _, err := prepare(family); !errors.Is(err, ErrPurchaseBinding) {
		t.Fatalf("unenrolled installation returned %v", err)
	}
	assertEmpty()
	f := playRegistryAuthority(t, now, v)
	enrollPlayRegistryFixture(t, j, f, PlayInstallationSession{Owner: owner, Family: family, Access: session}, now)
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER fail_challenge BEFORE INSERT ON billing_public_play_launch_challenges
	 BEGIN SELECT RAISE(FAIL,'synthetic write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if got, err := prepare(family); err == nil || got != (PublicPlayPreparation{}) {
		t.Fatal("failed challenge write exposed a reservation")
	}
	assertEmpty()
	if _, err := db.ExecContext(ctx, "DROP TRIGGER fail_challenge"); err != nil {
		t.Fatal(err)
	}
	if got, err := prepare(family); err != nil || got.AttemptID == "" || got.RequestHash == "" {
		t.Fatal("retry could not persist reservation and challenge", err)
	}
	otherFamily := "fedcba9876543210fedcba9876543210"
	if _, err := prepare(otherFamily); !errors.Is(err, ErrCheckoutBusy) {
		t.Fatalf("competing family returned %v", err)
	}
	if _, err := j.ChangePublicCheckout(ctx, 1, [32]byte{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := prepare(otherFamily); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("stopped gate returned %v", err)
	}
}
