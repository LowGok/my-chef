package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func reviewerSessionCall(h http.Handler, method, path, origin, proof, bearer, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://mychef.dev"+path, strings.NewReader(body))
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	if proof != "" {
		r.Header.Set(publicReviewerProofHeader, proof)
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	for _, cookie := range cookies {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func sessionFixtureChallenge(t *testing.T, h http.Handler, path, origin string) (string, []*http.Cookie) {
	t.Helper()
	w := reviewerSessionCall(h, http.MethodPost, path, origin, "", "", "")
	var payload struct{ Proof string }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &payload) != nil || len(payload.Proof) != 43 {
		t.Fatalf("challenge returned status %d", w.Code)
	}
	return payload.Proof, w.Result().Cookies()
}

func TestPublicReviewerSessionIsScopedToCurrentPolicyAndTransport(t *testing.T) {
	var sessions publicReviewerSessions
	account := publicReviewerAccount{id: 73, incarnation: strings.Repeat("a", 32)}
	policy := publicReviewerPolicy{revision: 2, closesAt: time.Now().Add(time.Hour)}
	if !sessions.open(policy, account) {
		t.Fatal("could not open the disposable reviewer scope")
	}
	h := sessions.handler(func(*http.Request) bool { return true }, func(_ context.Context, selected publicReviewerAccount, email, password string) [sha256.Size]byte {
		if selected == account && email == "reviewer@example.test" && password == "fixture only" {
			return [sha256.Size]byte{1}
		}
		return [sha256.Size]byte{}
	}, func(_ context.Context, selected publicReviewerAccount, _ [sha256.Size]byte) bool {
		return selected == account
	})
	login := `{"email":"reviewer@example.test","password":"fixture only"}`
	proof, _ := sessionFixtureChallenge(t, h, publicReviewerNativeChallenge, "")
	w := reviewerSessionCall(h, http.MethodPost, publicReviewerNativeLogin, "", proof, "", login)
	var native struct{ Token string }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &native) != nil || len(native.Token) != 64 || len(w.Result().Cookies()) != 0 {
		t.Fatal("native login did not issue an isolated bearer")
	}
	if reviewerSessionCall(h, http.MethodGet, publicReviewerNativeSession, "", "", native.Token, "").Code != http.StatusOK {
		t.Fatal("issued reviewer token could not load its own session")
	}
	if reviewerSessionCall(h, http.MethodPost, publicReviewerNativeLogin, "", proof, "", login).Code != http.StatusForbidden {
		t.Fatal("login proof was reusable")
	}
	if reviewerSessionCall(h, http.MethodGet, "/api/native/app/v1/profile", "", "", native.Token, "").Code != http.StatusNotFound {
		t.Fatal("the isolated reviewer endpoint exposed another route")
	}
	publicProof, browserCookies := sessionFixtureChallenge(t, h, publicReviewerBrowserChallenge, publicReviewerOrigin)
	w = reviewerSessionCall(h, http.MethodPost, publicReviewerBrowserLogin, publicReviewerOrigin, publicProof, "", login, browserCookies...)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusOK || len(cookies) != 1 || cookies[0].Name != publicReviewerSessionCookie ||
		!cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].Domain != "" || strings.Contains(w.Body.String(), cookies[0].Value) {
		t.Fatal("browser session did not stay in its separate protected cookie")
	}
	if reviewerSessionCall(h, http.MethodGet, publicReviewerBrowserSession, "", "", "", "", cookies...).Code != http.StatusOK {
		t.Fatal("issued browser cookie could not load its own session")
	}
	if reviewerSessionCall(h, http.MethodGet, publicReviewerNativeSession, "", "", cookies[0].Value, "").Code != http.StatusForbidden ||
		reviewerSessionCall(h, http.MethodGet, publicReviewerBrowserSession, "", "", "", "", &http.Cookie{Name: publicReviewerSessionCookie, Value: native.Token}).Code != http.StatusForbidden {
		t.Fatal("a reviewer session crossed its transport boundary")
	}
	if reviewerSessionCall(h, http.MethodGet, publicReviewerBrowserSession, "", "", "", "", &http.Cookie{Name: "mychef_session", Value: cookies[0].Value}).Code != http.StatusForbidden {
		t.Fatal("an ordinary browser session cookie was accepted")
	}
	sessions.close()
	if sessions.open(policy, account) || !sessions.open(publicReviewerPolicy{revision: 3, closesAt: policy.closesAt}, account) {
		t.Fatal("reviewer policy revision was not fenced on reopen")
	}
	if reviewerSessionCall(h, http.MethodGet, publicReviewerNativeSession, "", "", native.Token, "").Code != http.StatusForbidden ||
		reviewerSessionCall(h, http.MethodGet, publicReviewerBrowserSession, "", "", "", "", cookies...).Code != http.StatusForbidden {
		t.Fatal("a previously authorized session survived withdrawal and reopen")
	}
}

func TestPublicReviewerSessionCannotIssueAfterWithdrawalOrForRejectedCredentials(t *testing.T) {
	var sessions publicReviewerSessions
	account := publicReviewerAccount{id: 73, incarnation: strings.Repeat("b", 32)}
	policy := publicReviewerPolicy{revision: 4, closesAt: time.Now().Add(time.Hour)}
	if !sessions.open(policy, account) {
		t.Fatal("could not open the disposable reviewer scope")
	}
	h := sessions.handler(func(*http.Request) bool { return true }, func(_ context.Context, selected publicReviewerAccount, email, password string) [sha256.Size]byte {
		if email != "reviewer@example.test" || selected != account || password != "fixture only" {
			return [sha256.Size]byte{}
		}
		sessions.close()
		return [sha256.Size]byte{1}
	}, func(_ context.Context, selected publicReviewerAccount, _ [sha256.Size]byte) bool {
		return selected == account
	})
	for _, address := range []string{"ordinary@example.test", "reviewer@example.test"} {
		proof, _ := sessionFixtureChallenge(t, h, publicReviewerNativeChallenge, "")
		w := reviewerSessionCall(h, http.MethodPost, publicReviewerNativeLogin, "", proof, "", `{"email":"`+address+`","password":"fixture only"}`)
		if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), `"token"`) {
			t.Fatal("a rejected or withdrawn login issued a session")
		}
	}
}
