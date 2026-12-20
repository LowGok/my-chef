package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicReviewerLocalNativeAndBrowserWire(t *testing.T) {
	a, _ := testAPI(t)
	const password = "Disposable reviewer fixture 2026!"
	user, err := a.Auth.Register(t.Context(), auth.Registration{
		Email: "unix@reviewer.mychef.test", Username: "unixfixture", Password: password, FirstName: "Local", LastName: "Fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.DB.Model(&store.User{}).Where("user_id = ?", user.ID).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
		t.Fatal(err)
	}
	profile, err := a.Store.AccountProfile(t.Context(), user)
	if err != nil {
		t.Fatal(err)
	}
	handler, control, err := a.PublicReviewerLocalEntry(t.Context(), user.ID, profile.AccountInstance)
	if err != nil {
		t.Fatal(err)
	}
	relay := PublicReviewerRelay(reviewerRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		origin := request.Clone(request.Context())
		origin.URL.Scheme, origin.URL.Host = "", ""
		origin.RequestURI = origin.URL.RequestURI()
		if origin.Header.Get("Cf-Connecting-Ip") != "" || origin.Header.Get("X-Forwarded-For") != "" {
			t.Error("relay forwarded caller metadata")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, origin)
		return rec.Result(), nil
	}))
	source := "192.0.2.21"
	call := func(method, path, body string, status int, headers http.Header) *http.Response {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Host = "mychef.dev"
		request.Header = headers.Clone()
		if request.Header == nil {
			request.Header = make(http.Header)
		}
		request.Header.Set("Cf-Connecting-Ip", source)
		request.Header.Set(publicReviewerClientIPHeader, "198.51.100.99")
		request.Header.Set("X-Forwarded-For", "198.51.100.99")
		if body != "" {
			request.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		relay.ServeHTTP(rec, request)
		if rec.Code != status || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s returned %d, want %d with no-store", method, path, rec.Code, status)
		}
		response := rec.Result()
		t.Cleanup(func() { _ = response.Body.Close() })
		return response
	}
	credential, err := json.Marshal(map[string]string{"email": user.Email, "password": password})
	if err != nil {
		t.Fatal(err)
	}
	call(http.MethodGet, publicReviewerPolicyPath, "", http.StatusOK, nil)
	call(http.MethodPost, publicReviewerNativeChallenge, "", http.StatusForbidden, nil)
	state := control.Status()
	if _, err := control.Change(t.Context(), PublicReviewerPermit{Instance: state.Instance, ExpectedRevision: state.Revision,
		ClosesAtUnix: time.Now().Add(time.Minute).Unix()}); err != nil {
		t.Fatal(err)
	}
	challenge := func(path string, headers http.Header) (string, []*http.Cookie) {
		t.Helper()
		response := call(http.MethodPost, path, "", http.StatusOK, headers)
		var proof struct{ Proof string }
		if err := json.NewDecoder(response.Body).Decode(&proof); err != nil || proof.Proof == "" {
			t.Fatal("reviewer challenge proof missing")
		}
		return proof.Proof, response.Cookies()
	}

	proof, cookies := challenge(publicReviewerNativeChallenge, nil)
	if len(cookies) != 0 {
		t.Fatal("native challenge issued a browser cookie")
	}
	nativeProof := http.Header{publicReviewerProofHeader: {proof}}
	source = "192.0.2.22"
	call(http.MethodPost, publicReviewerNativeLogin, string(credential), http.StatusForbidden, nativeProof)
	source = "192.0.2.21"
	proof, _ = challenge(publicReviewerNativeChallenge, nil)
	nativeProof.Set(publicReviewerProofHeader, proof)
	var native struct{ Token string }
	if err := json.NewDecoder(call(http.MethodPost, publicReviewerNativeLogin, string(credential), http.StatusOK, nativeProof).Body).Decode(&native); err != nil || native.Token == "" {
		t.Fatal("native session token missing")
	}
	bearer := http.Header{"Authorization": {"Bearer " + native.Token}}
	if got := call(http.MethodGet, "/api/native/app/v1/reviewer/profile", "", http.StatusOK, bearer).Header.Get("X-MyChef-User"); got == "" {
		t.Fatal("native Profile omitted user header")
	}

	browser := http.Header{"Origin": {publicReviewerOrigin}}
	proof, cookies = challenge(publicReviewerBrowserChallenge, browser)
	if len(cookies) != 1 || cookies[0].Name != publicReviewerCookie || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatal("browser challenge cookie differs")
	}
	browser.Set("Cookie", cookies[0].Name+"="+cookies[0].Value+"; unrelated=changes-nothing")
	browser.Set(publicReviewerProofHeader, proof)
	login := call(http.MethodPost, publicReviewerBrowserLogin, string(credential), http.StatusOK, browser)
	var csrf struct{ CSRFToken string }
	if err := json.NewDecoder(login.Body).Decode(&csrf); err != nil || csrf.CSRFToken == "" {
		t.Fatal("browser CSRF token missing")
	}
	cookies = login.Cookies()
	if len(cookies) != 1 || cookies[0].Name != publicReviewerSessionCookie {
		t.Fatal("browser session cookie missing")
	}
	session := http.Header{"Cookie": {cookies[0].Name + "=" + cookies[0].Value}}
	call(http.MethodGet, "/api/v1/shopping/2026-12-07", "", http.StatusOK, session)
	call(http.MethodGet, "/api/v1/menus?from=2026-12-07&to=2026-12-14", "", http.StatusOK, session)
	session.Set("Authorization", bearer.Get("Authorization"))
	call(http.MethodGet, publicReviewerBrowserSession, "", http.StatusNotFound, session)
	session.Del("Authorization")
	for _, path := range []string{"/api/v1/newsletter/signup", "/api/native/app/v1/billing/checkout", "/api/native/app/v1/signup", "/ordinary-policy"} {
		call(http.MethodPost, path, "", http.StatusNotFound, bearer)
	}
	browserLogout := session.Clone()
	browserLogout.Set("Origin", publicReviewerOrigin)
	browserLogout.Set("X-CSRF-Token", csrf.CSRFToken)
	cookies = call(http.MethodPost, publicReviewerBrowserLogout, "", http.StatusNoContent, browserLogout).Cookies()
	if len(cookies) != 1 || cookies[0].Name != publicReviewerSessionCookie || cookies[0].MaxAge >= 0 {
		t.Fatal("browser logout omitted the cleared session cookie")
	}
	call(http.MethodGet, publicReviewerBrowserSession, "", http.StatusForbidden, session)
	if _, err := control.Change(t.Context(), PublicReviewerPermit{Instance: state.Instance, ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	call(http.MethodGet, publicReviewerNativeSession, "", http.StatusForbidden, bearer)
}

func TestPublicReviewerLocalRefusesOrdinaryOrSyncGrace(t *testing.T) {
	a, _ := testAPI(t)
	ctx := t.Context()
	policy, err := a.Store.PublicNativeIdentityPolicy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy, err = a.Store.SetPublicNativeIdentityPolicy(ctx, policy.Revision, true, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	assertClosed := func() {
		t.Helper()
		h, c, err := a.PublicReviewerLocalEntry(ctx, 71, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		if err == nil || h != nil || c != nil {
			t.Fatal("reviewer activated beside ordinary access or sync grace")
		}
	}
	assertClosed()
	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, policy.Revision, false, time.Now().Add(time.Minute).Unix(), time.Now()); err != nil {
		t.Fatal(err)
	}
	assertClosed()
}
