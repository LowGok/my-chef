package httpapi

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicOrdinaryReminderRoutesRequireCurrentNativeAuthority(t *testing.T) {
	a, private := testAPI(t)
	ctx := t.Context()
	at := time.Now()
	a.Config.Verification = &auth.EmailVerification{}
	owner, err := a.Auth.Register(ctx, auth.Registration{
		Email: "reminder-owner@example.test", Username: "reminder-fixture", Password: "fixture reminder owner password",
		FirstName: "Reminder", LastName: "Fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.DB.Model(&owner).Update("email_verified_at", at.Unix()).Error; err != nil {
		t.Fatal(err)
	}
	reminders, err := store.NewReminderSettings(a.Store, bytes.Repeat([]byte{7}, 32), store.EntitlementReader(store.FixtureEntitlementLease{}, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := reminders.SetIdentityProviderRoute(store.PublicNativeLane, "production", func(provider string) bool { return provider == "fcm" }); err != nil {
		t.Fatal(err)
	}
	a.Config.Reminders = reminders
	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, at); err != nil {
		t.Fatal(err)
	}
	edge, assertion := publicReviewerEdgeFixture(t)
	entry := a.publicReviewerEntry(&publicReviewerSessions{}, edge)
	jwt := assertion(nil)
	request := func(method, path, body, bearer string, trusted bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.19")
		if trusted {
			r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		}
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		response := httptest.NewRecorder()
		entry.ServeHTTP(response, r)
		return response
	}
	anonymous := nativeReply(t, request(http.MethodPost, nativeAppPrefix+"session", `{"platform":"android"}`, "", true), http.StatusCreated)
	const login = `{"email":"reminder-owner@example.test","password":"fixture reminder owner password"}`
	signed := nativeReply(t, request(http.MethodPost, nativeAppPrefix+"login", login, anonymous.AccessToken, true), http.StatusOK)
	privateSession := nativeReply(t, callNative(private, http.MethodPost, "/session", `{"platform":"android"}`, ""), http.StatusCreated)
	const preferences = "planning-reminders"
	const installation = preferences + "/installation"
	const optIn = `{"zone":"Europe/Brussels","current":true,"advance":false}`
	token := `{"token":"` + strings.Repeat("3", 64) + `","osAllowed":true}`
	for _, step := range []struct {
		method, path, body, bearer string
		trusted                    bool
		want                       int
	}{
		{http.MethodGet, nativeAppPrefix + preferences, "", signed.AccessToken, false, http.StatusNotFound},
		{http.MethodGet, nativeAppPrefix + preferences, "", privateSession.AccessToken, true, http.StatusUnauthorized},
		{http.MethodPut, "/api/v1/" + preferences, optIn, "", true, http.StatusNotFound},
		{http.MethodPut, nativeAppPrefix + installation, token, signed.AccessToken, true, http.StatusForbidden},
		{http.MethodPut, nativeAppPrefix + preferences, optIn, signed.AccessToken, true, http.StatusOK},
		{http.MethodPut, nativeAppPrefix + installation + "?extra=1", token, signed.AccessToken, true, http.StatusNotFound},
		{http.MethodPut, nativeAppPrefix + installation, token, signed.AccessToken, true, http.StatusNoContent},
		{http.MethodDelete, nativeAppPrefix + installation, "", signed.AccessToken, true, http.StatusNoContent},
	} {
		if got := request(step.method, step.path, step.body, step.bearer, step.trusted); got.Code != step.want {
			t.Errorf("%s %s gave %d, want %d", step.method, step.path, got.Code, step.want)
		}
	}
	var installs int
	if err := a.Store.SQL.QueryRow("SELECT count(*) FROM reminder_installations").Scan(&installs); err != nil || installs != 0 {
		t.Fatalf("public opt-out left a registration: %d %v", installs, err)
	}
	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 1, false, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := request(http.MethodPut, nativeAppPrefix+installation, token, signed.AccessToken, true); got.Code != http.StatusNotFound {
		t.Fatalf("withdrawn native policy admitted a reminder registration: %d", got.Code)
	}
}
