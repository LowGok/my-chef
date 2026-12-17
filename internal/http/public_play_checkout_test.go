package httpapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/store"
)

type playInstallationStatusTransport struct{}

func (playInstallationStatusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Request: req, Header: http.Header{
		"Date": {time.Now().UTC().Format(http.TimeFormat)}, "Cache-Control": {"public, max-age=120"},
	}, Body: io.NopCloser(strings.NewReader(`{"entries":{}}`))}, nil
}

type playAuthorizationTransport func(*http.Request) (*http.Response, error)

func (transport playAuthorizationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestPublicPlayCheckoutPreparationRequiresLiveOrdinaryAndroidSession(t *testing.T) {
	t.Run("launch and refusal", func(t *testing.T) { exercisePublicPlayCheckout(t, false) })
	t.Run("withdraw during provider", func(t *testing.T) { exercisePublicPlayCheckout(t, true) })
}

func exercisePublicPlayCheckout(t *testing.T, withdraw bool) {
	ctx := t.Context()
	a, private := testAPI(t)
	path := filepath.Join(t.TempDir(), "checkout.lifecycle")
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
		Email: "checkout@example.test", Username: "checkout-fixture", Password: "disposable checkout secret",
		FirstName: "Checkout", LastName: "Fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	edge, assertion := publicReviewerEdgeFixture(t)
	entry := a.publicReviewerEntry(&publicReviewerSessions{}, edge)
	jwt := assertion(nil)
	do := func(h http.Handler, method, path, body, bearer, edgeAssertion, origin string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.19")
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		if edgeAssertion != "" {
			r.Header.Set("Cf-Access-Jwt-Assertion", edgeAssertion)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	native := func(suffix, body, token string) *httptest.ResponseRecorder {
		return do(entry, http.MethodPost, nativeAppPrefix+suffix, body, token, jwt, "")
	}
	signIn := func(platform string) auth.NativeTokens {
		t.Helper()
		anonymous := nativeReply(t, native("session", `{"platform":"`+platform+`"}`, ""), http.StatusCreated)
		return nativeReply(t, native("login", `{"email":"checkout@example.test","password":"disposable checkout secret"}`,
			anonymous.AccessToken), http.StatusOK)
	}
	android := signIn("android")
	ios := signIn("ios")
	preview := nativeReply(t, callNative(private, http.MethodPost, "/session", `{"platform":"android"}`, ""), http.StatusCreated)

	const monthly = `{"interval":"monthly"}`
	post := func(body, bearer string) *httptest.ResponseRecorder {
		return native("billing/play/prepare", body, bearer)
	}
	check := func(rec *httptest.ResponseRecorder, status int) {
		t.Helper()
		if rec.Code != status {
			t.Fatalf("checkout preparation returned %d, want %d", rec.Code, status)
		}
	}
	offersPath := nativeAppPrefix + "billing/play/offers"
	offers := func(bearer string) *httptest.ResponseRecorder {
		return do(entry, http.MethodGet, offersPath, "", bearer, jwt, "")
	}
	check(offers(android.AccessToken), http.StatusNotFound)
	check(post(monthly, android.AccessToken), http.StatusNotFound)
	challenge := func(token string) *httptest.ResponseRecorder {
		return native(publicPlayChallengeSuffix, `{}`, token)
	}
	check(challenge(android.AccessToken), http.StatusNotFound)
	scope := sha256.Sum256([]byte("disposable approved release"))
	signer := sha256.Sum256([]byte("fixture Play signer"))
	var expectedHash string
	var beforeSubmission func()
	var decoderCalls int
	entered := make(chan struct{})
	transport := playAuthorizationTransport(func(req *http.Request) (*http.Response, error) {
		decoderCalls++
		if withdraw {
			if a.Store.AccountWork.TryLock() {
				a.Store.AccountWork.Unlock()
			} else {
				t.Error("the common account lock still spans the provider request")
			}
			close(entered)
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		body, err := io.ReadAll(req.Body)
		if err != nil || req.URL.String() != "https://playintegrity.googleapis.com/v1/dev.mychef.app:decodeIntegrityToken" ||
			string(body) != `{"integrity_token":"fixture-integrity-token"}` {
			t.Errorf("unexpected fixture decoder request: %v", err)
			return nil, billing.ErrStoreUnavailable
		}
		result := fmt.Sprintf(`{"tokenPayloadExternal":{"requestDetails":{"requestPackageName":"dev.mychef.app","requestHash":%q,"timestampMillis":%q},"appIntegrity":{"packageName":"dev.mychef.app","appRecognitionVerdict":"PLAY_RECOGNIZED","versionCode":"23","certificateSha256Digest":[%q]}}}`,
			expectedHash, fmt.Sprint(time.Now().UnixMilli()), base64.RawURLEncoding.EncodeToString(signer[:]))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(result))}, nil
	})
	verifier, err := billing.NewPlayIntegrityVerifier(billing.PlayIntegrityConfig{
		Package: billing.AppSandboxBundle, VersionCode: 23, Scope: scope,
		Certificates: [][32]byte{signer},
		AccessToken: func(context.Context) (string, error) {
			if expectedHash == "" {
				t.Error("prepare must never contact Google or obtain its token")
				return "", billing.ErrStoreUnavailable
			}
			if beforeSubmission != nil {
				beforeSubmission()
			}
			return "fixture-google-access", nil
		},
	}, &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	stores := make(map[billing.Store]PublicSubscriberStore)
	for _, seller := range []billing.Store{billing.Apple, billing.Play} {
		stores[seller] = PublicSubscriberStore{Provider: &publicSubscriberProof{}, Offers: []billing.Offer{
			{Store: seller, Environment: billing.Production, App: billing.AppSandboxBundle, Product: "monthly", Interval: billing.Monthly},
			{Store: seller, Environment: billing.Production, App: billing.AppSandboxBundle, Product: "annual", Interval: billing.Annual},
		}}
	}
	play := stores[billing.Play]
	play.InboxKey = sha256.Sum256([]byte("fixture inbox key"))
	play.Offers[0].BasePlan, play.Offers[1].BasePlan = "monthly", "annual"
	snapshot, err := billing.FetchAndroidAttestationStatus(ctx, &http.Client{Transport: playInstallationStatusTransport{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fresh := snapshot
	play.PlayCheckout = &PublicPlayCheckout{Integrity: verifier, Revision: 1, CloudProjectNumber: 12345,
		AttestationStatus: func() *billing.AndroidAttestationStatus { return fresh }}
	stores[billing.Play] = play
	runtime, err := NewPublicSubscriberBilling(ctx, a.Store, lifecycle, stores)
	if err != nil {
		t.Fatal(err)
	}
	a.Config.PublicSubscriberBilling = runtime
	check(post(monthly, android.AccessToken), http.StatusUnauthorized)
	if err := a.Store.DB.Model(&user).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
		t.Fatal(err)
	}
	check(post(monthly, android.AccessToken), http.StatusNotFound)
	check(challenge(android.AccessToken), http.StatusNotFound)
	check(offers(android.AccessToken), http.StatusNotFound)
	if _, err := runtime.journal.ChangePublicCheckout(ctx, 0, scope, true); err != nil {
		t.Fatal(err)
	}
	available := offers(android.AccessToken)
	check(available, http.StatusOK)
	if available.Header().Get("Cache-Control") != "no-store" || available.Header().Get("X-MyChef-User") != fmt.Sprint(user.ID) {
		t.Fatal("checkout availability was cacheable or unbound from its authenticated account")
	}
	var terms struct {
		Currency string `json:"currency"`
		Offers   []struct {
			Interval    string `json:"interval"`
			PriceMicros int64  `json:"priceMicros"`
		} `json:"offers"`
	}
	if err := json.Unmarshal(available.Body.Bytes(), &terms); err != nil ||
		terms.Currency != "EUR" || len(terms.Offers) != 2 ||
		terms.Offers[0].Interval != "monthly" || terms.Offers[0].PriceMicros != 6_990_000 ||
		terms.Offers[1].Interval != "annual" || terms.Offers[1].PriceMicros != 69_900_000 {
		t.Fatal("checkout availability did not carry both approved offers")
	}
	for _, text := range []string{"attemptId", "scope", "project", "signature", "proof", "basePlan", "product"} {
		if strings.Contains(available.Body.String(), text) {
			t.Fatal("checkout discovery exposed purchase or provider authority")
		}
	}
	inspect, err := sql.Open("sqlite3", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inspect.Close() }()
	var attempts int
	if err := inspect.QueryRowContext(ctx, `SELECT COUNT(*) FROM billing_attempts`).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatal("reading Play offers wrote billing attempt state", attempts, err)
	}
	check(do(entry, http.MethodGet, offersPath+"?interval=annual", "", android.AccessToken, jwt, ""), http.StatusNotFound)
	check(do(entry, http.MethodPost, offersPath, "{}", android.AccessToken, jwt, ""), http.StatusNotFound)
	check(do(entry, http.MethodGet, offersPath, "", android.AccessToken, jwt, "https://mychef.dev"), http.StatusNotFound)
	check(do(entry, http.MethodGet, offersPath, "", android.AccessToken, "", ""), http.StatusNotFound)
	check(do(entry, http.MethodGet, "/api/v1/billing/play/offers", "", android.AccessToken, jwt, ""), http.StatusNotFound)
	for _, bearer := range []string{"", ios.AccessToken, preview.AccessToken} {
		check(offers(bearer), http.StatusUnauthorized)
		check(post(monthly, bearer), http.StatusUnauthorized)
		check(challenge(bearer), http.StatusUnauthorized)
	}
	installationPath := nativeAppPrefix + publicPlayChallengeSuffix
	check(do(entry, http.MethodPost, installationPath, `{}`, android.AccessToken, "", ""), http.StatusNotFound)
	check(do(entry, http.MethodPost, installationPath+"?", `{}`, android.AccessToken, jwt, ""), http.StatusNotFound)
	check(do(entry, http.MethodPost, installationPath, `{}`, android.AccessToken, jwt, "https://mychef.dev"), http.StatusNotFound)
	check(do(entry, http.MethodPost, "/api/v1/"+publicPlayChallengeSuffix, `{}`, android.AccessToken, jwt, ""), http.StatusNotFound)
	check(do(private, http.MethodPost, installationPath, `{}`, android.AccessToken, jwt, ""), http.StatusNotFound)
	check(native(publicPlayChallengeSuffix, `{"account":"substitute"}`, android.AccessToken), http.StatusBadRequest)
	check(native(publicPlayChallengeSuffix, `null`, android.AccessToken), http.StatusBadRequest)
	fresh = nil
	check(offers(android.AccessToken), http.StatusServiceUnavailable)
	check(post(monthly, android.AccessToken), http.StatusServiceUnavailable)
	check(challenge(android.AccessToken), http.StatusServiceUnavailable)
	fresh = snapshot
	var slotContext struct {
		Slot       string `json:"slot"`
		Registered bool   `json:"registered"`
	}
	contextReply := native(publicPlayContextSuffix, `{}`, android.AccessToken)
	check(contextReply, http.StatusOK)
	if err := json.Unmarshal(contextReply.Body.Bytes(), &slotContext); err != nil || slotContext.Registered || len(slotContext.Slot) != 43 ||
		contextReply.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("an incomplete Play installation slot was returned", err)
	}
	response := challenge(android.AccessToken)
	check(response, http.StatusOK)
	var enrollment struct {
		Challenge string `json:"challenge"`
		Slot      string `json:"slot"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &enrollment); err != nil || len(enrollment.Challenge) != 43 || enrollment.Slot != slotContext.Slot ||
		response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("an incomplete enrollment challenge was returned", err)
	}
	check(native(publicPlayEnrollSuffix, `{"challenge":"`+enrollment.Challenge+`","certificates":["AQ","Ag"]}`, android.AccessToken), http.StatusNotFound)
	check(native(publicPlayEnrollSuffix, `{"challenge":"`+enrollment.Challenge+`","certificates":["AQ==","Ag"]}`, android.AccessToken), http.StatusBadRequest)

	check(post(`{"interval":"monthly","account":"substitute"}`, android.AccessToken), http.StatusBadRequest)
	const exact = nativeAppPrefix + "billing/play/prepare"
	check(do(entry, http.MethodPost, exact, monthly, android.AccessToken, "", ""), http.StatusNotFound)
	check(do(entry, http.MethodPost, exact+"?", monthly, android.AccessToken, jwt, ""), http.StatusNotFound)
	check(do(entry, http.MethodPost, exact, monthly, android.AccessToken, jwt, "https://mychef.dev"), http.StatusNotFound)
	check(do(entry, http.MethodPost, "/api/v1/billing/play/prepare", monthly, android.AccessToken, jwt, ""), http.StatusNotFound)
	check(do(private, http.MethodPost, exact, monthly, android.AccessToken, jwt, ""), http.StatusNotFound)

	check(post(monthly, android.AccessToken), http.StatusNotFound)
	var enrolledID [32]byte
	var installationKey *ecdsa.PrivateKey
	if err := a.Auth.WithPublicNativePurchaseSession(auth.WithNativeIdentityPolicy(
		auth.WithNativeIdentity(ctx, store.PublicNativeLane), 1, 0), android.AccessToken, "android", func(actor auth.NativePurchaseSession) error {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return err
		}
		installationKey = key
		point, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
		if err != nil {
			return err
		}
		// Record a synthetic pre-enrolled credential on the disposable
		// journal only. Certificate validation is tested in billing.
		enrolledID = sha256.Sum256(point)
		authority := sha256.Sum256(append(binary.BigEndian.AppendUint64(nil, 23), signer[:]...))
		inspect, err := sql.Open("sqlite3", "file:"+path+"?_pragma=busy_timeout(5000)")
		if err != nil {
			return err
		}
		defer func() { _ = inspect.Close() }()
		at := time.Now()
		_, err = inspect.ExecContext(ctx, `INSERT INTO billing_play_installation_keys
 (incarnation,family,environment,scope,authority,key_id,public_key,serials,issued_ns,expires_ns)
 VALUES(?,?,?,?,?,?,?,?,?,?)`, actor.Owner, actor.Family, billing.Production, scope[:], authority[:],
			enrolledID[:], point, `["1"]`, at.UnixNano(), at.Add(time.Hour).UnixNano())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	confirm := func(token string, id [32]byte) *httptest.ResponseRecorder {
		return native(publicPlayConfirmSuffix, `{"keyId":"`+base64.RawURLEncoding.EncodeToString(id[:])+`"}`, token)
	}
	check(confirm(android.AccessToken, enrolledID), http.StatusNoContent)
	check(challenge(android.AccessToken), http.StatusNotFound)
	otherFamily := signIn("android")
	check(confirm(otherFamily.AccessToken, enrolledID), http.StatusNotFound)
	wrongID := enrolledID
	wrongID[0] ^= 1
	check(confirm(android.AccessToken, wrongID), http.StatusNotFound)

	prepare := func(token string) billing.PublicPlayPreparation {
		t.Helper()
		rec := post(monthly, token)
		check(rec, http.StatusOK)
		var proof billing.PublicPlayPreparation
		if err := json.Unmarshal(rec.Body.Bytes(), &proof); err != nil ||
			proof.AttemptID == "" || proof.Binding == "" || proof.CloudProjectNumber != "12345" ||
			proof.Product != "monthly" || proof.BasePlan != "monthly" || proof.Interval != billing.Monthly || proof.PriceMicros != 6_990_000 ||
			proof.Scope != base64.RawURLEncoding.EncodeToString(scope[:]) || len(proof.RequestHash) != 43 || len(proof.ProofDigest) != 43 || !proof.ExpiresAt.After(time.Now()) ||
			strings.Contains(rec.Body.String(), "incarnation") {
			t.Fatal("an incomplete or overbroad challenge was returned", err)
		}
		return proof
	}
	first := prepare(android.AccessToken)
	second := prepare(android.AccessToken)
	if first.AttemptID != second.AttemptID || first.RequestHash == second.RequestHash {
		t.Fatal("retry did not replace the challenge on the same unused reservation")
	}
	refreshed := nativeReply(t, native("refresh", `{"refreshToken":"`+android.RefreshToken+`"}`, ""), http.StatusOK)
	check(post(monthly, android.AccessToken), http.StatusUnauthorized)
	check(confirm(android.AccessToken, enrolledID), http.StatusUnauthorized)
	check(confirm(refreshed.AccessToken, enrolledID), http.StatusNoContent)
	contextReply = native(publicPlayContextSuffix, `{}`, refreshed.AccessToken)
	check(contextReply, http.StatusOK)
	if err := json.Unmarshal(contextReply.Body.Bytes(), &slotContext); err != nil || !slotContext.Registered || slotContext.Slot != enrollment.Slot {
		t.Fatal("refresh changed the installed Play key slot", err)
	}
	if third := prepare(refreshed.AccessToken); third.AttemptID != first.AttemptID || third.RequestHash == second.RequestHash {
		t.Fatal("the current access token did not acquire a fresh challenge on its family")
	}
	sign := func(payload string) string {
		t.Helper()
		bytes, err := base64.RawURLEncoding.DecodeString(payload)
		if err != nil || len(bytes) != 32 {
			t.Fatal("bad signing payload", err)
		}
		hash := sha256.Sum256(bytes)
		signature, err := ecdsa.SignASN1(rand.Reader, installationKey, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(signature)
	}
	launchBody := func(prepared billing.PublicPlayPreparation, signature string) string {
		return fmt.Sprintf(`{"attemptId":%q,"requestHash":%q,"integrityToken":"fixture-integrity-token","signature":%q}`,
			prepared.AttemptID, prepared.RequestHash, signature)
	}
	prepared := prepare(refreshed.AccessToken)
	expectedHash = prepared.RequestHash
	req := launchBody(prepared, sign(prepared.ProofDigest))
	pinnedPath := nativeAppPrefix + publicPlayLaunchSuffix
	check(do(entry, http.MethodPost, pinnedPath, req, refreshed.AccessToken, jwt, "https://mychef.dev"), http.StatusNotFound)
	check(native(publicPlayLaunchSuffix, req, ios.AccessToken), http.StatusUnauthorized)
	check(native(publicPlayLaunchSuffix, req, otherFamily.AccessToken), http.StatusNotFound)
	check(native(publicPlayLaunchSuffix, launchBody(prepared, "AQ"), refreshed.AccessToken), http.StatusNotFound)
	if decoderCalls != 0 {
		t.Fatal("unauthorized native calls reached the decoder")
	}
	var rotated auth.NativeTokens
	beforeSubmission = func() {
		rotated = nativeReply(t, native("refresh", `{"refreshToken":"`+refreshed.RefreshToken+`"}`, ""), http.StatusOK)
	}
	check(native(publicPlayLaunchSuffix, req, refreshed.AccessToken), http.StatusServiceUnavailable)
	if decoderCalls != 0 || rotated.AccessToken == "" {
		t.Fatal("session rotated before send but reached the decoder")
	}
	beforeSubmission = nil
	prepared = prepare(rotated.AccessToken)
	expectedHash = prepared.RequestHash
	req = launchBody(prepared, sign(prepared.ProofDigest))
	if withdraw {
		finished := make(chan *httptest.ResponseRecorder, 1)
		go func() { finished <- native(publicPlayLaunchSuffix, req, rotated.AccessToken) }()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("the fixture provider never received an authorized submission")
		}
		stopCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := a.Store.SetPublicNativeIdentityPolicy(stopCtx, 0, false, 0, time.Now()); err == nil || stopCtx.Err() != nil {
			t.Fatal("stale withdrawal was not refused promptly", err)
		}
		select {
		case <-finished:
			t.Fatal("stale withdrawal interrupted the admitted request")
		default:
		}
		if _, err := a.Store.SetPublicNativeIdentityPolicy(stopCtx, 1, false, 0, time.Now()); err != nil {
			t.Fatal("withdrawal waited on the provider reply instead of canceling it", err)
		}
		select {
		case rec := <-finished:
			check(rec, http.StatusServiceUnavailable)
		case <-time.After(time.Second):
			t.Fatal("withdrawal left the native request running")
		}
		check(native(publicPlayLaunchSuffix, req, rotated.AccessToken), http.StatusNotFound)
		return
	}
	grantReply := native(publicPlayLaunchSuffix, req, rotated.AccessToken)
	check(grantReply, http.StatusOK)
	var grant billing.PublicPlayGrant
	if err := json.Unmarshal(grantReply.Body.Bytes(), &grant); err != nil || grant.Millis != 5000 || len(grant.Permit) != 64 || decoderCalls != 1 {
		t.Fatal("unexpected grant or duplicate decoder calls", err)
	}
	check(native(publicPlayLaunchSuffix, req, rotated.AccessToken), http.StatusNotFound)
	check(offers(rotated.AccessToken), http.StatusNotFound)
	if _, err := runtime.journal.ChangePublicCheckout(ctx, 1, [32]byte{}, false); err != nil {
		t.Fatal(err)
	}
	check(post(monthly, rotated.AccessToken), http.StatusNotFound)
	check(offers(rotated.AccessToken), http.StatusNotFound)
	check(challenge(rotated.AccessToken), http.StatusNotFound)
	check(confirm(rotated.AccessToken, enrolledID), http.StatusNotFound)
	refusalBody := fmt.Sprintf(`{"attemptId":%q,"permit":%q}`, prepared.AttemptID, grant.Permit)
	refusalReply := native(publicPlayRefusalChallengeSuffix, refusalBody, rotated.AccessToken)
	check(refusalReply, http.StatusOK)
	var refusal billing.PublicPlayRefusalChallenge
	if err := json.Unmarshal(refusalReply.Body.Bytes(), &refusal); err != nil || len(refusal.Challenge) != 43 || len(refusal.ProofDigest) != 43 {
		t.Fatal("bad refusal challenge", err)
	}
	reject := fmt.Sprintf(`{"attemptId":%q,"permit":%q,"challenge":%q,"signature":%q}`,
		prepared.AttemptID, grant.Permit, refusal.Challenge, sign(refusal.ProofDigest))
	check(native(publicPlayRefusalSuffix, reject, rotated.AccessToken), http.StatusNoContent)
	check(native(publicPlayRefusalSuffix, reject, rotated.AccessToken), http.StatusNotFound)
	if decoderCalls != 1 {
		t.Fatal("refusal or replay contacted the Play decoder")
	}
}
