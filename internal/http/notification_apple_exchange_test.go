package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/store"
)

func TestAppleReminderExchangeRequiresVerifiedNativeLane(t *testing.T) {
	a, preview := testAPI(t)
	ctx := t.Context()
	at := time.Now()
	clock := at
	_ = nativeFixtureLogin(t, a, preview)
	if err := a.Store.DB.Exec("UPDATE users SET email_verified_at=unixepoch() WHERE email=?", "native-http@example.test").Error; err != nil {
		t.Fatal(err)
	}
	a.Config.Verification = &auth.EmailVerification{}
	a.Config.NativeAppIngress = true
	reminders, err := store.NewReminderSettings(a.Store, bytes.Repeat([]byte{7}, 32), store.EntitlementReader(store.FixtureEntitlementLease{}, nil), func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	for _, lane := range []string{"app", store.PublicNativeLane} {
		if err := reminders.SetIdentityProviderRoute(lane, "production", func(provider string) bool { return provider == "apns" }); err != nil {
			t.Fatal(err)
		}
	}
	a.Config.Reminders = reminders
	if _, err := a.Store.SetNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
		t.Fatal(err)
	}
	edge, assertion := publicReviewerEdgeFixture(t)
	publicEntry := func() http.Handler { return a.publicReviewerEntry(&publicReviewerSessions{}, edge) }
	jwt := assertion(nil)
	publicRequest := func(h http.Handler, method, path, body, bearer string, trusted bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.31")
		if trusted {
			r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const route = "/planning-reminders/apple/"
	const login = `{"email":"native-http@example.test","password":"Garden native 2026!"}`
	const prefs = `{"zone":"Europe/Brussels","current":true,"advance":false}`
	const anonymous = `{"platform":"ios"}`
	const evidence = "c3ludGhldGljIGF0dGVzdGF0aW9u"
	private := a.Handler(nil)
	public := publicEntry()
	pilotAnon := nativeReply(t, callAppNative(private, http.MethodPost, "/session", anonymous, ""), http.StatusCreated)
	pilot := nativeReply(t, callAppNative(private, http.MethodPost, "/login", login, pilotAnon.AccessToken), http.StatusOK)
	publicAnon := nativeReply(t, publicRequest(public, http.MethodPost, nativeAppPrefix+"session", anonymous, "", true), http.StatusCreated)
	destination := nativeReply(t, publicRequest(public, http.MethodPost, nativeAppPrefix+"login", login, publicAnon.AccessToken, true), http.StatusOK)
	token := strings.Repeat("b9", 32)
	if got := callAppNative(private, http.MethodPut, "/planning-reminders", prefs, pilot.AccessToken).Code; got != 200 {
		t.Fatal("Pilot opt-in failed", got)
	}
	if got := callAppNative(private, http.MethodPut, "/planning-reminders/installation", `{"token":"`+token+`","osAllowed":true}`, pilot.AccessToken).Code; got != 204 {
		t.Fatal("Pilot registration failed", got)
	}
	if got := publicRequest(public, http.MethodPut, nativeAppPrefix+"planning-reminders", prefs, destination.AccessToken, true).Code; got != 200 {
		t.Fatal("public opt-in failed", got)
	}
	prepareBody := `{"attestation":"` + evidence + `"}`
	if w := callAppNative(private, http.MethodPost, route+"prepare", prepareBody, pilot.AccessToken); w.Code != 404 {
		t.Fatal("handoff route opened with no verifier", w.Code)
	}
	if w := publicRequest(public, http.MethodPost, nativeAppPrefix+strings.TrimPrefix(route+"issue", "/"), prepareBody, destination.AccessToken, true); w.Code != 404 {
		t.Fatal("public handoff route opened with no verifier", w.Code)
	}
	const prepareBootstrap = `{"operation":"prepare"}`
	if w := callAppNative(private, http.MethodPost, route+"bootstrap", prepareBootstrap, pilot.AccessToken); w.Code != 404 {
		t.Fatal("private bootstrap opened with no verifier", w.Code)
	}
	if w := publicRequest(public, http.MethodPost, nativeAppPrefix+strings.TrimPrefix(route+"bootstrap", "/"),
		prepareBootstrap, destination.AccessToken, true); w.Code != 404 {
		t.Fatal("public bootstrap opened with no verifier", w.Code)
	}
	var logs bytes.Buffer
	a.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	var authorize func(store.AppleReminderVerification) bool
	var callbacks int
	allowNotifications := true
	device := sha256.Sum256([]byte("disposable same-app device key"))
	a.Config.AppleReminderVerifier = func(_ context.Context, requested store.AppleReminderVerification) (store.AppleReminderDevice, error) {
		callbacks++
		expected := []byte("synthetic attestation")
		if requested.Operation == "enroll" {
			expected = append(append([]byte(nil), device[:]...), expected...)
		}
		if authorize == nil || !authorize(requested) || !bytes.Equal(requested.Evidence, expected) {
			return store.AppleReminderDevice{}, errors.New("private verifier detail")
		}
		return store.AppleReminderDevice{
			Device: device, Build: sha256.Sum256([]byte(requested.Lane)), NotificationsAllowed: allowNotifications,
		}, nil
	}
	private, public = a.Handler(nil), publicEntry()
	if got := publicRequest(public, http.MethodPut, nativeAppPrefix+"planning-reminders/installation",
		`{"token":"`+strings.Repeat("a4", 32)+`","osAllowed":true}`, destination.AccessToken, true).Code; got != 403 {
		t.Fatal("public iOS direct registration bypassed the device exchange", got)
	}
	var expectedClientData [32]byte
	var recoverBody string
	requestBody := func(call func(string, string) *httptest.ResponseRecorder, action string, fields map[string]string) string {
		t.Helper()
		payload := map[string]string{"operation": action}
		for key, value := range fields {
			payload[key] = value
		}
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		w := call(route+"bootstrap", string(body))
		var challenge struct {
			Bootstrap         string
			ClientDataHash    string
			ExpiresAt         int64
			ServerTime        int64
			EnrollmentReceipt string
		}
		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &challenge) != nil ||
			len(challenge.Bootstrap) != 32 || challenge.ServerTime != clock.Unix() || challenge.ExpiresAt != clock.Add(90*time.Second).Unix() {
			t.Fatalf("authenticated %s bootstrap was not issued: %d", action, w.Code)
		}
		hash, err := base64.StdEncoding.Strict().DecodeString(challenge.ClientDataHash)
		if err != nil || len(hash) != 32 || bytes.Contains(w.Body.Bytes(), []byte("family")) {
			t.Fatal("bootstrap response did not contain only an opaque client assertion hash")
		}
		copy(expectedClientData[:], hash)
		delete(payload, "operation")
		payload["bootstrap"] = challenge.Bootstrap
		payload["attestation"] = evidence
		if action == "enroll" {
			if opaque, err := base64.StdEncoding.Strict().DecodeString(challenge.EnrollmentReceipt); err != nil || len(opaque) < 32 || len(opaque) > 256 {
				t.Fatal("enrollment bootstrap omitted safe recovery receipt")
			}
			encoded, err := json.Marshal(map[string]string{
				"bootstrap": challenge.Bootstrap, "enrollmentKey": payload["enrollmentKey"], "receipt": challenge.EnrollmentReceipt,
			})
			if err != nil {
				t.Fatal(err)
			}
			recoverBody = string(encoded)
			payload["attestation"] = base64.StdEncoding.EncodeToString(append(append([]byte(nil), device[:]...), []byte("synthetic attestation")...))
		}
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	pilotCall := func(path, body string) *httptest.ResponseRecorder {
		return callAppNative(private, http.MethodPost, path, body, pilot.AccessToken)
	}
	publicCall := func(path, body string) *httptest.ResponseRecorder {
		return publicRequest(public, http.MethodPost, nativeAppPrefix+strings.TrimPrefix(path, "/"), body, destination.AccessToken, true)
	}
	makeAuthorization := func(action, lane, access, ticket, attempt, proof string, extra ...string) func(store.AppleReminderVerification) bool {
		policy := auth.WithNativeIdentity(ctx, lane)
		policy = auth.WithNativeIdentityPolicy(policy, 1, 0)
		binding, err := a.Auth.NativeLoad(policy, access)
		if err != nil || binding.Session.UserID == nil {
			t.Fatal("native fixture authority missing", err)
		}
		user := *binding.Session.UserID
		session := auth.Hash(access)
		parts := []string{"mychef-apns-exchange-v1", action, lane, binding.FamilyID, strconv.FormatInt(user, 10),
			session, ticket, attempt, proof}
		digest := sha256.Sum256([]byte(strings.Join(append(parts, extra...), "\x00")))
		return func(req store.AppleReminderVerification) bool {
			return req.Operation == action && req.Lane == lane && req.Family == binding.FamilyID &&
				req.Actor.Native && req.Actor.UserID == user && req.Actor.SessionHash == session &&
				req.RequestDigest == digest && req.ClientDataHash == expectedClientData
		}
	}
	for _, bad := range []struct {
		method, path, body, bearer string
		trusted                    bool
		want                       int
	}{
		{"POST", "/api/v1" + route + "prepare", prepareBody, "", true, 404},
		{"POST", nativeAppPrefix + strings.TrimPrefix(route+"issue", "/"), prepareBody, destination.AccessToken, false, 404},
		{"POST", nativeAppPrefix + strings.TrimPrefix(route+"issue?ticket=skip", "/"), prepareBody, destination.AccessToken, true, 404},
		{"GET", nativeAppPrefix + strings.TrimPrefix(route+"status", "/"), "", destination.AccessToken, true, 404},
	} {
		if got := publicRequest(public, bad.method, bad.path, bad.body, bad.bearer, bad.trusted).Code; got != bad.want {
			t.Fatalf("public route check %s gave %d, want %d", bad.path, got, bad.want)
		}
	}
	if callNative(private, http.MethodPost, route+"prepare", prepareBody, "").Code != 404 || callbacks != 0 {
		t.Fatal("Preview or an invalid request reached the verifier")
	}

	for _, invalid := range []string{
		route + "%70repare", route + "extra/../prepare", route + "prepare?mode=unsafe", route + "prepare?",
	} {
		if w := callAppNative(private, http.MethodPost, invalid, prepareBody, pilot.AccessToken); w.Code != 404 {
			t.Fatalf("private handoff accepted a noncanonical path %s with %d", invalid, w.Code)
		}
	}
	androidAnon := nativeReply(t, callAppNative(private, http.MethodPost, "/session", `{"platform":"android"}`, ""), http.StatusCreated)
	android := nativeReply(t, callAppNative(private, http.MethodPost, "/login", login, androidAnon.AccessToken), http.StatusOK)
	if got := callAppNative(private, http.MethodPost, route+"prepare", prepareBody, android.AccessToken).Code; got != 404 || callbacks != 0 {
		t.Fatal("Android reached the iOS verifier", got)
	}

	enrollmentKey := hex.EncodeToString(device[:])
	authorize = makeAuthorization("enroll", "app", pilot.AccessToken, "", "", "", enrollmentKey)
	enrollment := requestBody(pilotCall, "enroll", map[string]string{"enrollmentKey": enrollmentKey})
	allowNotifications = false
	if w := pilotCall(route+"enroll", enrollment); w.Code != 204 || w.Body.Len() != 0 {
		t.Fatal("key enrollment did not return an empty response", w.Code)
	}
	allowNotifications = true
	afterEnrollment := callbacks
	if w := pilotCall(route+"enroll", enrollment); w.Code != 403 || callbacks != afterEnrollment {
		t.Fatal("enrollment reused the same challenge", w.Code)
	}
	if w := publicCall(route+"recover-enroll", recoverBody); w.Code != 403 || callbacks != afterEnrollment {
		t.Fatal("Pilot enrollment recovery accepted public credentials or reached verifier", w.Code)
	}
	if w := pilotCall(route+"recover-enroll", recoverBody); w.Code != 200 ||
		strings.TrimSpace(w.Body.String()) != `{"enrolled":false}` || callbacks != afterEnrollment {
		t.Fatal("uncommitted Pilot enrollment did not return scoped negative evidence", w.Code)
	}

	authorize = makeAuthorization("prepare", "app", pilot.AccessToken, "", "", "")
	if got := callAppNative(private, http.MethodPost, route+"prepare", `{"attestation":"`+evidence+`","token":"leak"}`, pilot.AccessToken).Code; got != 400 {
		t.Fatal("unrecognized raw token field accepted", got)
	}
	expiringPrepare := requestBody(pilotCall, "prepare", nil)
	beforeExpired := callbacks
	clock = at.Add(2 * time.Minute)
	if w := pilotCall(route+"prepare", expiringPrepare); w.Code != 403 || callbacks != beforeExpired {
		t.Fatal("expired bootstrap reached attestation verification", w.Code)
	}
	clock = at
	replacedPrepare := requestBody(pilotCall, "prepare", nil)
	prepareFinal := requestBody(pilotCall, "prepare", nil)
	if prepareFinal == replacedPrepare {
		t.Fatal("reissued bootstrap was not random")
	}
	if w := pilotCall(route+"prepare", replacedPrepare); w.Code != 403 || callbacks != beforeExpired {
		t.Fatal("superseded bootstrap reached attestation verification", w.Code)
	}
	prepared := pilotCall(route+"prepare", prepareFinal)
	var ticket struct{ Ticket, SourceReference string }
	if prepared.Code != 201 || json.Unmarshal(prepared.Body.Bytes(), &ticket) != nil || len(ticket.Ticket) != 64 ||
		ticket.SourceReference == "" {
		t.Fatal("verified source did not receive an opaque ticket", prepared.Code)
	}
	ticketSecret, err := hex.DecodeString(ticket.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	ticketHash := sha256.Sum256(ticketSecret)
	clear(ticketSecret)
	if err := a.Store.DB.Exec("UPDATE reminder_apple_handoffs SET expires_unix=? WHERE ticket_hash=?", at.Unix(), ticketHash[:]).Error; err != nil {
		t.Fatal(err)
	}
	issuePath := nativeAppPrefix + strings.TrimPrefix(route+"issue", "/")
	authorize = makeAuthorization("issue", store.PublicNativeLane, destination.AccessToken, "", "", "", ticket.SourceReference)
	issueFields := map[string]string{"sourceReference": ticket.SourceReference}
	badEvidence := strings.Replace(requestBody(publicCall, "issue", issueFields), evidence, "Zm9yZ2Vk", 1)
	if w := publicRequest(public, http.MethodPost, issuePath, badEvidence, destination.AccessToken, true); w.Code != 403 || strings.Contains(w.Body.String(), "private verifier") {
		t.Fatal("invalid device assertion was not denied generically", w.Code)
	}
	beforeDeniedReplay := callbacks
	if w := publicRequest(public, http.MethodPost, issuePath, strings.Replace(badEvidence, "Zm9yZ2Vk", evidence, 1),
		destination.AccessToken, true); w.Code != 403 || callbacks != beforeDeniedReplay {
		t.Fatal("previously denied assertion's bootstrap was reusable", w.Code)
	}
	issueBody := requestBody(publicCall, "issue", issueFields)
	countBefore := callbacks
	if w := publicRequest(public, http.MethodPost, issuePath, issueBody, pilot.AccessToken, true); w.Code != 401 || callbacks != countBefore {
		t.Fatal("Pilot bearer reached the public verifier", w.Code)
	}
	if w := publicRequest(public, http.MethodPost, issuePath, strings.Repeat("x", 24*1024+1), destination.AccessToken, true); w.Code != 400 || callbacks != countBefore {
		t.Fatal("oversized exchange reached the verifier", w.Code)
	}
	issued := publicRequest(public, http.MethodPost, issuePath, issueBody, destination.AccessToken, true)
	var challenge struct {
		Attempt, DestinationFamily, DestinationLane, Challenge string
		RecoveryProof, DestinationReference                    string
		ExpiresAt                                              int64
	}
	if issued.Code != 200 || json.Unmarshal(issued.Body.Bytes(), &challenge) != nil || challenge.DestinationLane != store.PublicNativeLane ||
		challenge.ExpiresAt <= at.Unix() || len(challenge.Attempt) != 32 || len(challenge.Challenge) != 64 ||
		len(challenge.RecoveryProof) != 64 || challenge.DestinationReference == "" {
		t.Fatal("verified destination did not receive the exact challenge envelope", issued.Code)
	}
	nonce, err := hex.DecodeString(challenge.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := hex.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, raw)
	mac.Write([]byte("mychef-apns-handoff-v1\x00" + challenge.DestinationFamily + "\x00"))
	mac.Write(nonce)
	proof := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	authorize = makeAuthorization("complete", store.PublicNativeLane, destination.AccessToken, "", challenge.Attempt, proof)
	completePath := nativeAppPrefix + strings.TrimPrefix(route+"complete", "/")
	completeFields := map[string]string{"attempt": challenge.Attempt, "proof": proof}
	completeBody := requestBody(publicCall, "complete", completeFields)
	altered := base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))
	beforeAltered := callbacks
	if w := publicRequest(public, http.MethodPost, completePath, strings.Replace(completeBody, proof, altered, 1), destination.AccessToken, true); w.Code != 403 || callbacks != beforeAltered {
		t.Fatal("assertion authenticated different proof bytes", w.Code)
	}
	allowNotifications = false
	if w := publicRequest(public, http.MethodPost, completePath, completeBody, destination.AccessToken, true); w.Code != 403 {
		t.Fatal("verified device without current opt-in completed the exchange", w.Code)
	}
	allowNotifications = true
	completeBody = requestBody(publicCall, "complete", completeFields)
	if w := publicRequest(public, http.MethodPost, completePath, completeBody, destination.AccessToken, true); w.Code != 204 || w.Body.Len() != 0 {
		t.Fatal("authorized proof could not complete without a token response", w.Code)
	}
	if w := publicRequest(public, http.MethodPost, completePath, completeBody, destination.AccessToken, true); w.Code != 403 {
		t.Fatal("completed proof replay returned", w.Code)
	}
	authorize = makeAuthorization("status", store.PublicNativeLane, destination.AccessToken, "", challenge.Attempt, "")
	statusPath := nativeAppPrefix + strings.TrimPrefix(route+"status", "/")
	statusBody := requestBody(publicCall, "status", map[string]string{"attempt": challenge.Attempt})
	familyAnon := nativeReply(t, publicRequest(public, http.MethodPost, nativeAppPrefix+"session", anonymous, "", true), http.StatusCreated)
	otherFamily := nativeReply(t, publicRequest(public, http.MethodPost, nativeAppPrefix+"login", login, familyAnon.AccessToken, true), http.StatusOK)
	beforeDifferentFamily := callbacks
	if w := publicRequest(public, http.MethodPost, statusPath, statusBody, otherFamily.AccessToken, true); w.Code != 403 || callbacks != beforeDifferentFamily {
		t.Fatal("bootstrap crossed to another signed family of the same account", w.Code)
	}
	newSession := nativeReply(t, publicRequest(public, http.MethodPost, nativeAppPrefix+"refresh",
		`{"refreshToken":"`+destination.RefreshToken+`"}`, "", true), http.StatusOK)
	beforeRefresh := callbacks
	if w := publicRequest(public, http.MethodPost, statusPath, statusBody, newSession.AccessToken, true); w.Code != 403 || callbacks != beforeRefresh {
		t.Fatal("bootstrap crossed to a replacement session in the same family", w.Code)
	}
	destination = newSession
	authorize = makeAuthorization("status", store.PublicNativeLane, destination.AccessToken, "", challenge.Attempt, "")
	statusBody = requestBody(publicCall, "status", map[string]string{"attempt": challenge.Attempt})

	w := publicRequest(public, http.MethodPost, statusPath, statusBody, destination.AccessToken, true)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"confirmed":true}` ||
		w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("lost success response did not have a private readback", w.Code)
	}
	if err := a.Store.DB.Exec("UPDATE reminder_apple_handoff_receipts SET expires_unix=? WHERE attempt=?", at.Unix(), challenge.Attempt).Error; err != nil {
		t.Fatal(err)
	}
	oldCallbackHash := sha256.Sum256(append([]byte("mychef-apns-callback-v1\x00"), raw...))
	oldCallbackDigest := hex.EncodeToString(oldCallbackHash[:])
	lateStatus := map[string]string{"attempt": challenge.Attempt, "recoveryProof": challenge.RecoveryProof, "callbackDigest": oldCallbackDigest}
	authorize = makeAuthorization("status", store.PublicNativeLane, destination.AccessToken, "", challenge.Attempt, "", oldCallbackDigest, challenge.RecoveryProof)
	var lateResult struct {
		Confirmed       bool
		SourceReference string
	}
	if w := publicCall(route+"status", requestBody(publicCall, "status", lateStatus)); w.Code != 200 ||
		json.Unmarshal(w.Body.Bytes(), &lateResult) != nil || !lateResult.Confirmed || lateResult.SourceReference == "" {
		t.Fatal("the current destination could not recover after the handoff receipt expired", w.Code)
	}
	freshRaw := bytes.Repeat([]byte{0xac}, 32)
	freshToken := hex.EncodeToString(freshRaw)
	freshHash := sha256.Sum256(append([]byte("mychef-apns-callback-v1\x00"), freshRaw...))
	freshTag := hex.EncodeToString(freshHash[:])
	authorize = makeAuthorization("reserve", store.PublicNativeLane, destination.AccessToken, "", "", "", freshTag, "")
	reserved := publicCall(route+"reserve", requestBody(publicCall, "reserve", map[string]string{"callbackDigest": freshTag}))
	var registration struct {
		Permit                string
		ServerTime, ExpiresAt int64
	}
	if reserved.Code != 201 || json.Unmarshal(reserved.Body.Bytes(), &registration) != nil || len(registration.Permit) != 64 ||
		registration.ServerTime != clock.Unix() || registration.ExpiresAt != clock.Add(time.Minute).Unix() ||
		reserved.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("fresh reservation did not return a bounded private grant", reserved.Code)
	}
	authorize = makeAuthorization("register", store.PublicNativeLane, destination.AccessToken, "", "", "", freshTag, registration.Permit)
	commitBody := requestBody(publicCall, "register", map[string]string{"callbackDigest": freshTag, "permit": registration.Permit})
	commitBody = strings.TrimSuffix(commitBody, "}") + `,"callback":"` + freshToken + `"}`
	if result := publicCall(route+"register", commitBody); result.Code != 204 || result.Body.Len() != 0 {
		t.Fatal("the authorised native registration did not consume the exact permit", result.Code)
	}

	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 1, false, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	before := callbacks
	if w := publicRequest(public, http.MethodPost, statusPath, statusBody, destination.AccessToken, true); w.Code != 404 || callbacks != before {
		t.Fatal("withdrawn lane reached the verifier", w.Code)
	}
	for _, value := range []string{token, freshToken, freshTag, registration.Permit, ticket.Ticket, ticket.SourceReference, lateResult.SourceReference, challenge.DestinationReference, proof, evidence, challenge.Attempt, challenge.RecoveryProof, pilot.AccessToken, destination.AccessToken} {
		if strings.Contains(logs.String(), value) {
			t.Fatal("diagnostics disclosed private exchange material")
		}
	}
}
