package httpapi

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicAppleCheckoutRoutesAreExactNativePOSTs(t *testing.T) {
	for _, suffix := range []string{
		"billing/apple/installation/context",
		"billing/apple/installation/challenge",
		"billing/apple/installation/enroll",
		"billing/apple/prepare",
		"billing/apple/launch",
		"billing/apple/refusal/challenge",
		"billing/apple/refusal",
	} {
		t.Run(suffix, func(t *testing.T) {
			path := nativeAppPrefix + suffix
			if !publicOrdinaryRoute(httptest.NewRequest(http.MethodPost, path, nil)) {
				t.Fatalf("ordinary dispatcher does not admit %s", path)
			}
			for _, request := range []*http.Request{
				httptest.NewRequest(http.MethodGet, path, nil),
				httptest.NewRequest(http.MethodPost, path+"?", nil),
				httptest.NewRequest(http.MethodPost, path+"?source=other", nil),
				httptest.NewRequest(http.MethodPost, path+"/", nil),
				httptest.NewRequest(http.MethodPost, nativeDispatchPrefix+suffix, nil),
				httptest.NewRequest(http.MethodPost, nativePrefix+suffix, nil),
			} {
				if publicOrdinaryRoute(request) {
					t.Errorf("ordinary dispatcher admitted %s %s", request.Method, request.URL)
				}
			}
		})
	}
}

func TestPublicAppleCheckoutBindsTheOriginalIOSBearer(t *testing.T) {
	ctx := t.Context()
	a, private := testAPI(t)
	path := filepath.Join(t.TempDir(), "ios-checkout.lifecycle")
	initial, err := a.Store.InitializeLifecycleJournal(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.MigratePremiumJournal(ctx, a.Store.Path, path); err != nil {
		t.Fatal(err)
	}
	lifecycle, err := a.Store.OpenLifecycleJournal(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lifecycle.Close() })
	a.Config.Lifecycle = lifecycle
	user, err := a.Auth.Register(ctx, auth.Registration{
		Email: "ioscheckout@example.test", Username: "ios-checkout", Password: "disposable iOS checkout password",
		FirstName: "Checkout", LastName: "Fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.DB.Model(&user).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
		t.Fatal(err)
	}
	policy, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	edge, assertion := publicReviewerEdgeFixture(t)
	reviewers := &publicReviewerSessions{}
	entry := a.publicReviewerEntry(reviewers, edge)
	jwt := assertion(nil)
	do := func(handler http.Handler, path, body, bearer, token string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.31")
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if token != "" {
			r.Header.Set("Cf-Access-Jwt-Assertion", token)
		}
		for name, value := range headers {
			r.Header.Add(name, value)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	native := func(suffix, body, bearer string) *httptest.ResponseRecorder {
		return do(entry, nativeAppPrefix+suffix, body, bearer, jwt, nil)
	}
	signIn := func(platform string) auth.NativeTokens {
		t.Helper()
		anonymous := nativeReply(t, native("session", `{"platform":"`+platform+`"}`, ""), http.StatusCreated)
		return nativeReply(t, native("login", `{"email":"ioscheckout@example.test","password":"disposable iOS checkout password"}`,
			anonymous.AccessToken), http.StatusOK)
	}
	check := func(rec *httptest.ResponseRecorder, status int) {
		t.Helper()
		if rec.Code != status || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("checkout returned %d (cache control %q), want %d no-store", rec.Code, rec.Header().Get("Cache-Control"), status)
		}
	}
	ios := signIn("ios")
	android := signIn("android")
	readOffers := func(token, suffix string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, nativeAppPrefix+"billing/apple/offers"+suffix, nil)
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.31")
		r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		r.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		entry.ServeHTTP(rec, r)
		return rec
	}
	check(readOffers(ios.AccessToken, ""), http.StatusNotFound)
	check(native(publicAppleContextSuffix, "{}", ios.AccessToken), http.StatusNotFound)
	scope := sha256.Sum256([]byte("disposable Apple checkout approval"))
	const app = "TEAM000000.dev.mychef.app"
	const build = "3"
	offers := func(seller billing.Store) []billing.Offer {
		return []billing.Offer{
			{Store: seller, Environment: billing.Production, App: billing.AppSandboxBundle, Product: "sample.monthly", Interval: billing.Monthly},
			{Store: seller, Environment: billing.Production, App: billing.AppSandboxBundle, Product: "sample.annual", Interval: billing.Annual},
		}
	}
	appleOffers, playOffers := offers(billing.Apple), offers(billing.Play)
	playOffers[0].BasePlan, playOffers[1].BasePlan = "monthly", "annual"
	runtime, err := NewPublicSubscriberBilling(ctx, a.Store, lifecycle, map[billing.Store]PublicSubscriberStore{
		billing.Apple: {Provider: &publicSubscriberProof{}, Offers: appleOffers,
			AppleCheckout: &PublicAppleCheckoutBinding{AppID: app, AttestedVersion: build, Group: "123456789", Revision: 1, Scope: scope}},
		billing.Play: {Provider: &publicSubscriberProof{}, Offers: playOffers, InboxKey: sha256.Sum256([]byte("fixture inbox"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.Config.PublicSubscriberBilling = runtime
	challengePath := nativeAppPrefix + publicAppleChallengeSuffix
	check(native(publicAppleChallengeSuffix, "{}", ios.AccessToken), http.StatusNotFound)
	for _, token := range []string{"", android.AccessToken} {
		check(native(publicAppleContextSuffix, "{}", token), http.StatusUnauthorized)
	}
	check(do(entry, challengePath, "{}", ios.AccessToken, "", nil), http.StatusNotFound)
	check(do(entry, challengePath, "{}", ios.AccessToken, jwt, map[string]string{"Cookie": "fixture=1"}), http.StatusNotFound)
	check(do(entry, challengePath, "{}", ios.AccessToken, jwt, map[string]string{"Origin": "https://mychef.dev"}), http.StatusNotFound)
	check(do(entry, challengePath+"?", "{}", ios.AccessToken, jwt, nil), http.StatusNotFound)
	check(do(entry, nativeDispatchPrefix+publicAppleChallengeSuffix, "{}", ios.AccessToken, jwt, nil), http.StatusNotFound)
	if rec := do(private, challengePath, "{}", ios.AccessToken, jwt, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("private listener admitted public Apple checkout: %d", rec.Code)
	}
	if _, err := runtime.journal.ChangePublicCheckout(ctx, 0, scope, true); err != nil {
		t.Fatal(err)
	}
	check(readOffers(ios.AccessToken, "?interval=annual"), http.StatusNotFound)
	check(readOffers(android.AccessToken, ""), http.StatusUnauthorized)
	quoted := readOffers(ios.AccessToken, "")
	check(quoted, http.StatusOK)
	if quoted.Header().Get("X-MyChef-User") != fmt.Sprint(user.ID) {
		t.Fatal("quoted Apple offers are not tied to their owner")
	}
	var terms struct {
		Currency, Storefront, Group string
		Offers                      []struct {
			Interval, Product string
			PriceMicros       int64
		}
	}
	if err := json.Unmarshal(quoted.Body.Bytes(), &terms); err != nil || terms.Currency != "EUR" ||
		terms.Storefront != "BEL" || terms.Group != "123456789" || len(terms.Offers) != 2 ||
		terms.Offers[0].Interval != "monthly" || terms.Offers[0].Product != appleOffers[0].Product || terms.Offers[0].PriceMicros != 6990000 ||
		terms.Offers[1].Interval != "annual" || terms.Offers[1].Product != appleOffers[1].Product || terms.Offers[1].PriceMicros != 69900000 {
		t.Fatal("discovery omitted or substituted the approved Apple offer terms", err)
	}
	inspect, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inspect.Close() })
	var reservations, enrollments int
	if err := inspect.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM billing_attempts),
 (SELECT COUNT(*) FROM billing_apple_enrollments)`).Scan(&reservations, &enrollments); err != nil || reservations != 0 || enrollments != 0 {
		t.Fatal("reading Apple offers wrote purchase or enrollment state", err)
	}
	check(native(publicAppleChallengeSuffix, "null", ios.AccessToken), http.StatusBadRequest)
	check(native(publicAppleChallengeSuffix, `{"owner":"arbitrary"}`, ios.AccessToken), http.StatusBadRequest)
	challenge := native(publicAppleChallengeSuffix, "{}", ios.AccessToken)
	check(challenge, http.StatusOK)
	var enrollment struct {
		Slot      string `json:"slot"`
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(challenge.Body.Bytes(), &enrollment); err != nil || len(enrollment.Slot) != 43 || len(enrollment.Challenge) != 43 ||
		challenge.Header().Get("X-MyChef-User") != fmt.Sprint(user.ID) {
		t.Fatal("invalid protected enrollment challenge", err)
	}
	enroll := fmt.Sprintf(`{"challenge":%q,"keyId":%q,"proof":"AQ"}`, enrollment.Challenge, enrollment.Challenge)
	check(native(publicAppleEnrollSuffix, enroll, ios.AccessToken), http.StatusNotFound)
	check(native(publicAppleEnrollSuffix, strings.Replace(enroll, `"AQ"`, `"AQ=="`, 1), ios.AccessToken), http.StatusBadRequest)

	// Seed a previously enrolled synthetic key. The certificate verifier is
	// exercised by billing tests. The HTTP path verifies a real assertion with
	// this key and must reject it when its access credential rotates.
	var actor auth.NativePurchaseSession
	authCtx := auth.WithNativeIdentityPolicy(auth.WithNativeIdentity(ctx, store.PublicNativeLane), policy.Revision, 0)
	if err := a.Auth.WithPublicNativePurchaseSession(authCtx, ios.AccessToken, "ios", func(live auth.NativePurchaseSession) error {
		actor = live
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	keyID := sha256.Sum256(point)
	authority := sha256.Sum256([]byte("mychef.apple.attest.policy.v1\x00" + app + "\x00false\x00false\x004\x00" + build))
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, `INSERT INTO billing_apple_attested_keys
 (incarnation,family,environment,scope,key_id,point,counter) VALUES(?,?,'production',?,?,?,0)`, actor.Owner, actor.Family, authority[:], keyID[:], point); err != nil {
		t.Fatal(err)
	}
	var installation billing.PublicAppleInstallation
	observed := native(publicAppleContextSuffix, "{}", ios.AccessToken)
	check(observed, http.StatusOK)
	if err := json.Unmarshal(observed.Body.Bytes(), &installation); err != nil || installation.Slot != enrollment.Slot || !installation.Registered {
		t.Fatal("the enrolled installation did not recover its opaque slot", err)
	}
	check(native(publicApplePrepareSuffix, `{"interval":"monthly","product":"equally-priced-substitute","group":"123456789"}`,
		ios.AccessToken), http.StatusNotFound)
	check(native(publicApplePrepareSuffix, `{"interval":"monthly","product":"sample.monthly","group":"987654321"}`,
		ios.AccessToken), http.StatusNotFound)
	if err := inspect.QueryRowContext(ctx, `SELECT COUNT(*) FROM billing_attempts`).Scan(&reservations); err != nil || reservations != 0 {
		t.Fatal("a stale catalog selection reserved a purchase", err)
	}
	prepare := func(token string) billing.PublicApplePreparation {
		t.Helper()
		reply := native(publicApplePrepareSuffix, `{"interval":"monthly","product":"sample.monthly","group":"123456789"}`, token)
		check(reply, http.StatusOK)
		var result struct {
			billing.PublicApplePreparation
			Group string `json:"group"`
		}
		if err := json.Unmarshal(reply.Body.Bytes(), &result); err != nil || result.Product != appleOffers[0].Product ||
			result.Interval != billing.Monthly || result.Group != terms.Group || len(result.Challenge) != 43 {
			t.Fatal("invalid trusted product, group and challenge", err)
		}
		return result.PublicApplePreparation
	}
	prepared := prepare(ios.AccessToken)
	refreshed := nativeReply(t, native("refresh", `{"refreshToken":"`+ios.RefreshToken+`"}`, ""), http.StatusOK)
	launchBody := func(prepared billing.PublicApplePreparation, counter uint32) string {
		t.Helper()
		assertion := publicAppleAssertion(t, prepared, app, build, key, counter, "mychef.storekit.launch.v1")
		return fmt.Sprintf(`{"attemptId":%q,"challenge":%q,"proof":%q}`, prepared.AttemptID, prepared.Challenge, assertion)
	}
	oldBody := launchBody(prepared, 1)
	check(native(publicAppleLaunchSuffix, oldBody, ios.AccessToken), http.StatusUnauthorized)
	check(native(publicAppleLaunchSuffix, oldBody, refreshed.AccessToken), http.StatusNotFound)
	reprepared := prepare(refreshed.AccessToken)
	if reprepared.AttemptID != prepared.AttemptID || reprepared.Challenge == prepared.Challenge {
		t.Fatal("bearer rotation did not retain the original attempt and invalidate the challenge")
	}
	refreshedBody := launchBody(reprepared, 2)
	launched := native(publicAppleLaunchSuffix, refreshedBody, refreshed.AccessToken)
	check(launched, http.StatusOK)
	var grant billing.PublicAppleGrant
	if err := json.Unmarshal(launched.Body.Bytes(), &grant); err != nil || len(grant.Permit) != 43 || grant.Millis != 5000 {
		t.Fatal("invalid bounded launch authority", err)
	}
	check(native(publicAppleLaunchSuffix, refreshedBody, refreshed.AccessToken), http.StatusNotFound)
	check(readOffers(refreshed.AccessToken, ""), http.StatusNotFound)
	if _, err := runtime.journal.ChangePublicCheckout(ctx, 1, [32]byte{}, false); err != nil {
		t.Fatal(err)
	}
	check(native(publicAppleContextSuffix, "{}", refreshed.AccessToken), http.StatusNotFound)
	check(readOffers(refreshed.AccessToken, ""), http.StatusNotFound)
	outcome, err := runtime.journal.PublicCheckoutOutcome(ctx, actor.Owner, actor.Family, prepared.AttemptID)
	if err != nil || outcome.Offer.Product != appleOffers[0].Product {
		t.Fatal("stop lost the original same-account attempt", err)
	}
	challengeBody := fmt.Sprintf(`{"attemptId":%q,"permit":%q}`, prepared.AttemptID, grant.Permit)
	// This handler uses the real clock. The billing fixture separately checks the exact cutoff.
	time.Sleep(time.Duration(grant.Millis) * time.Millisecond)
	refusalChallenge := native("billing/apple/refusal/challenge", challengeBody, refreshed.AccessToken)
	check(refusalChallenge, http.StatusOK)
	check(native("billing/apple/refusal/challenge", challengeBody, android.AccessToken), http.StatusUnauthorized)
	var refusal struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(refusalChallenge.Body.Bytes(), &refusal); err != nil || len(refusal.Challenge) != 43 {
		t.Fatal("invalid refusal challenge", err)
	}
	permitBytes, err := base64.RawURLEncoding.DecodeString(grant.Permit)
	if err != nil {
		t.Fatal(err)
	}
	refusalNonce, err := base64.RawURLEncoding.DecodeString(refusal.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	refusalProofNonce := sha256.Sum256(append(permitBytes, refusalNonce...))
	refusalAttempt := prepared
	refusalAttempt.Challenge = base64.RawURLEncoding.EncodeToString(refusalProofNonce[:])
	refusalProof := publicAppleAssertion(t, refusalAttempt, app, build, key, 3, "mychef.public.storekit.refusal.v1")
	refusalBody := fmt.Sprintf(`{"attemptId":%q,"permit":%q,"challenge":%q,"proof":%q}`,
		prepared.AttemptID, grant.Permit, refusal.Challenge, refusalProof)
	check(native("billing/apple/refusal", refusalBody, refreshed.AccessToken), http.StatusNoContent)
	check(native("billing/apple/refusal", refusalBody, refreshed.AccessToken), http.StatusNotFound)
	if _, err := runtime.journal.PublicCheckoutOutcome(ctx, actor.Owner, actor.Family, prepared.AttemptID); err == nil {
		t.Fatal("cancelled attempt still has an unresolved purchase")
	}
	if !reviewers.open(publicReviewerPolicy{revision: 2, closesAt: time.Now().Add(time.Minute)},
		publicReviewerAccount{id: user.ID, incarnation: actor.Owner}) {
		t.Fatal("reviewer fixture did not open")
	}
	check(native(publicAppleContextSuffix, "{}", refreshed.AccessToken), http.StatusNotFound)
}

func publicAppleAssertion(t *testing.T, item billing.PublicApplePreparation, app, build string, key *ecdsa.PrivateKey, counter uint32, purpose string) string {
	t.Helper()
	challenge, err := base64.RawURLEncoding.DecodeString(item.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	message := []byte(purpose + "\x00production\x00" + item.AttemptID + "\x00" + item.Binding + "\x00" + string(item.Interval) + "\x00")
	clientHash := sha256.Sum256(append(message, challenge...))
	authData := make([]byte, 37)
	appHash := sha256.Sum256([]byte(app))
	copy(authData, appHash[:])
	binary.BigEndian.PutUint32(authData[33:], counter)
	extensions, err := cbor.Marshal(map[string]any{"apple_validation_category_01": []byte{4, 0, 0, 0}, "apple_bundle_version_01": build})
	if err != nil {
		t.Fatal(err)
	}
	authData = append(authData, extensions...)
	signed := sha256.Sum256(append(append([]byte(nil), authData...), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, key, signed[:])
	if err != nil {
		t.Fatal(err)
	}
	result, err := cbor.Marshal(map[string][]byte{"authenticatorData": authData, "signature": signature})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(result)
}
