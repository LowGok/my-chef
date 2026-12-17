package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
)

func TestPublicOrdinaryAccountProfileAndDeletion(t *testing.T) {
	for _, transport := range []string{"native", "browser"} {
		t.Run(transport, func(t *testing.T) {
			a, private, owner, priorSession := lifecycleHTTPFixture(t)
			ctx := t.Context()
			if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, time.Now()); err != nil {
				t.Fatal(err)
			}
			edge, assertion := publicReviewerEdgeFixture(t)
			entry := a.publicReviewerEntry(&publicReviewerSessions{}, edge)
			proof := assertion(nil)
			prefix := "/api/v1/"
			if transport == "native" {
				prefix = nativeAppPrefix
			}
			var publicCookie *http.Cookie
			callPublic := func(method, suffix, body, bearer string) *httptest.ResponseRecorder {
				t.Helper()
				r := httptest.NewRequest(method, prefix+suffix, strings.NewReader(body))
				r.Header.Set("Cf-Access-Jwt-Assertion", proof)
				r.Header.Set(publicReviewerClientIPHeader, "192.0.2.34")
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Idempotency-Key", strings.Repeat("a", 32))
				if bearer != "" {
					r.Header.Set("Authorization", "Bearer "+bearer)
				}
				if publicCookie != nil {
					r.AddCookie(publicCookie)
					r.Header.Set("Origin", auth.PublicBrowserOrigin)
					r.Header.Set("X-CSRF-Token", auth.CSRF(publicCookie.Value))
				}
				w := httptest.NewRecorder()
				entry.ServeHTTP(w, r)
				for _, c := range w.Result().Cookies() {
					if c.Name == publicBrowserSessionCookie {
						publicCookie = c
					}
				}
				return w
			}
			const body = `{"currentPassword":"` + lifecyclePassword + `","confirmation":"DELETE"}`
			if got := callPublic(http.MethodPost, "account/deletion", body, ""); got.Code != http.StatusUnauthorized {
				t.Fatalf("signed-out public deletion returned %d", got.Code)
			}
			login := credentialJSON(t, map[string]string{"email": owner.Email, "password": lifecyclePassword})
			var access string
			if transport == "native" {
				initial := nativeReply(t, callPublic(http.MethodPost, "session", `{"platform":"android"}`, ""), http.StatusCreated)
				access = nativeReply(t, callPublic(http.MethodPost, "login", login, initial.AccessToken), http.StatusOK).AccessToken
			} else {
				if got := callPublic(http.MethodGet, "session", "", ""); got.Code != http.StatusOK || publicCookie == nil {
					t.Fatalf("browser session setup returned %d", got.Code)
				}
				if got := callPublic(http.MethodPost, "login", login, ""); got.Code != http.StatusOK {
					t.Fatalf("browser login returned %d", got.Code)
				}
			}
			update := `{"username":"lifecycle","firstName":"Updated","lastName":"Fixture","birthdate":null,"sex":null,"preferences":{"diet":[],"allergens":[],"dislikes":[],"technique":[],"effort":"Quick weekday meals"}}`
			if got := callPublic(http.MethodPut, "profile", update, access); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "Updated") {
				t.Fatalf("public profile update returned %d", got.Code)
			}
			if got := callPublic(http.MethodPost, "account/deletion", strings.Replace(body, "DELETE", "cancel", 1), access); got.Code != http.StatusBadRequest {
				t.Fatalf("deletion without confirmation returned %d", got.Code)
			}
			if got := callPublic(http.MethodPost, "account/deletion", body, access); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "deleted") {
				t.Fatalf("confirmed public deletion returned %d", got.Code)
			}
			if transport == "browser" && (publicCookie == nil || publicCookie.MaxAge >= 0 || !publicCookie.Secure) {
				t.Fatal("account deletion did not expire the public browser cookie")
			}
			if got := callPublic(http.MethodGet, "profile", "", access); got.Code != http.StatusUnauthorized {
				t.Fatalf("deleted account retained a public credential: %d", got.Code)
			}
			if got := call(private, http.MethodGet, "/api/v1/profile", "", priorSession, "", ""); got.Code != http.StatusUnauthorized {
				t.Fatalf("account deletion retained the prior owner's private credential: %d", got.Code)
			}
		})
	}
}
