package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/domain"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicReviewerCoreJourneyOverTLS(t *testing.T) {
	a, private := testAPI(t)
	a.Config.Planning = &store.PlanningPolicy{HouseholdZone: store.ConfirmedPlanningZone}
	password := "Fixture reviewer 2026!"
	const week = "2026-12-07"
	const menus = "/menus?from=" + week + "&to=2026-12-14"
	const shopping = "/shopping/" + week
	seed := func(name, meal string) store.User {
		t.Helper()
		u, err := a.Auth.Register(t.Context(), auth.Registration{
			Email: name + "@reviewer.mychef.test", Username: name, Password: password, FirstName: "Fixture", LastName: "Reviewer",
		})
		if err != nil {
			t.Fatal("could not seed the disposable account")
		}
		if err := a.Store.DB.Model(&store.User{}).Where("user_id = ?", u.ID).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
			t.Fatal("could not verify the disposable account")
		}
		if err := a.Store.DB.Create(&store.Meal{CreatorID: u.ID, CreationDate: week, RecipeTitle: meal, ImageStatus: "unavailable"}).Error; err != nil {
			t.Fatal("could not seed the disposable meal")
		}
		return u
	}
	reviewer := seed("reviewer", "Fixture weekly soup")
	other := seed("ordinary", "Other account meal")
	profile, err := a.Store.AccountProfile(t.Context(), reviewer)
	if err != nil {
		t.Fatal("could not load the reviewer incarnation")
	}
	control := newPublicReviewerControl(a.Store, publicReviewerAccount{id: reviewer.ID, incarnation: profile.AccountInstance})
	state := control.Status()
	edge, assertion := publicReviewerEdgeFixture(t)
	server := httptest.NewTLSServer(a.publicReviewerEntry(&control.sessions, edge))
	t.Cleanup(server.Close)
	if _, err := control.Change(t.Context(), PublicReviewerPermit{Instance: state.Instance, ExpectedRevision: state.Revision,
		ClosesAtUnix: time.Now().Add(time.Minute).Unix()}); err != nil {
		t.Fatal("could not open the synthetic only reviewer window")
	}
	browser := server.Client()
	browser.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	native := &http.Client{Transport: browser.Transport}
	jwt := assertion(nil)
	callTLS := func(client *http.Client, method, path, body string, headers map[string]string, status int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		req.Header.Set(publicReviewerClientIPHeader, "192.0.2.21")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal("local TLS request failed")
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != status {
			t.Fatalf("%s %s returned %d, want %d", method, path, response.StatusCode, status)
		}
		data, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal("could not read local response")
		}
		return data
	}
	login := func(client *http.Client, prefix, origin, email string, status int) (result struct{ Token, CSRFToken string }) {
		t.Helper()
		headers := map[string]string{}
		if origin != "" {
			headers["Origin"] = origin
		}
		var challenge struct{ Proof string }
		if err := json.Unmarshal(callTLS(client, http.MethodPost, prefix+"/reviewer/challenge", "", headers, http.StatusOK), &challenge); err != nil || challenge.Proof == "" {
			t.Fatal("missing challenge")
		}
		headers[publicReviewerProofHeader] = challenge.Proof
		data, _ := json.Marshal(map[string]string{"email": email, "password": password})
		body := callTLS(client, http.MethodPost, prefix+"/reviewer/login", string(data), headers, status)
		if status == http.StatusOK && json.Unmarshal(body, &result) != nil {
			t.Fatal("invalid reviewer login response")
		}
		return result
	}
	browserLogin := login(browser, "/api/v1", publicReviewerOrigin, reviewer.Email, http.StatusOK)
	login(native, "/api/native/app/v1", "", other.Email, http.StatusForbidden)
	nativeLogin := login(native, "/api/native/app/v1", "", reviewer.Email, http.StatusOK)
	if len(browserLogin.CSRFToken) != 64 || browserLogin.Token != "" || len(nativeLogin.Token) != 64 {
		t.Fatal("reviewer credential types were not kept separate")
	}
	authorization := map[string]string{"Authorization": "Bearer " + nativeLogin.Token}
	if got := callTLS(native, http.MethodGet, "/api/native/app/v1/reviewer/profile", "", authorization, http.StatusOK); !strings.Contains(string(got), profile.AccountInstance) {
		t.Fatal("the native reviewer did not receive the approved account incarnation")
	}
	for _, data := range [][]byte{
		callTLS(browser, http.MethodGet, "/api/v1"+menus, "", nil, http.StatusOK),
		callTLS(native, http.MethodGet, "/api/native/app/v1"+menus, "", authorization, http.StatusOK),
	} {
		if !strings.Contains(string(data), "Fixture weekly soup") || strings.Contains(string(data), "Other account meal") {
			t.Fatal("Meals did not return only the synthetic reviewer rows")
		}
	}
	var list domain.ShoppingList
	if json.Unmarshal(callTLS(browser, http.MethodGet, "/api/v1"+shopping, "", nil, http.StatusOK), &list) != nil {
		t.Fatal("invalid initial shopping response")
	}
	list.Items = append(list.Items, domain.ShoppingItem{ID: "fixture-oats", Name: "Reviewer oats", State: "buy", Manual: true})
	data, _ := json.Marshal(list)
	callTLS(browser, http.MethodPut, "/api/v1"+shopping, string(data), map[string]string{"Origin": publicReviewerOrigin}, http.StatusForbidden)
	callTLS(browser, http.MethodPut, "/api/v1"+shopping, string(data), map[string]string{"Origin": publicReviewerOrigin, "X-CSRF-Token": browserLogin.CSRFToken}, http.StatusOK)
	if saved := callTLS(native, http.MethodGet, "/api/native/app/v1"+shopping, "", authorization, http.StatusOK); !strings.Contains(string(saved), "Reviewer oats") {
		t.Fatal("the native reviewer could not read the committed list")
	}
	if untouched, err := a.Store.Shopping(t.Context(), other.ID, week); err != nil || len(untouched.Items) != 0 {
		t.Fatal("the other synthetic account was changed")
	}
	if response := reviewerSessionCall(private, http.MethodGet, "/api/native/v1/profile", "", "", nativeLogin.Token, ""); response.Code != http.StatusUnauthorized {
		t.Fatal("reviewer access was accepted by Preview")
	}
	callTLS(native, http.MethodGet, "/api/v1"+shopping, "", authorization, http.StatusForbidden)
	callTLS(native, http.MethodGet, "/api/native/app/v1"+menus+"&userId=1", "", authorization, http.StatusBadRequest)
	callTLS(native, http.MethodPost, "/api/native/app/v1/billing/checkout", "{}", authorization, http.StatusNotFound)
	callTLS(browser, http.MethodGet, "/api/v1/planning", "", nil, http.StatusNotFound)
	callTLS(native, http.MethodPut, "/api/native/app/v1/planning/zone", `{"zone":"UTC"}`, authorization, http.StatusNotFound)
	callTLS(native, http.MethodPost, "/api/native/app/v1/reviewer/logout", "", authorization, http.StatusNoContent)
	callTLS(native, http.MethodGet, "/api/native/app/v1/reviewer/profile", "", authorization, http.StatusForbidden)
	callTLS(browser, http.MethodGet, publicReviewerBrowserSession, "", nil, http.StatusOK)
	nativeLogin = login(native, "/api/native/app/v1", "", reviewer.Email, http.StatusOK)
	authorization["Authorization"] = "Bearer " + nativeLogin.Token

	// Copy the old cookie before sign-out to prove server revocation.
	requestURL, _ := url.Parse(server.URL)
	var oldCookie string
	for _, cookie := range browser.Jar.Cookies(requestURL) {
		if cookie.Name == publicReviewerSessionCookie {
			oldCookie = cookie.String()
		}
	}
	if oldCookie == "" {
		t.Fatal("reviewer browser cookie missing")
	}
	callTLS(browser, http.MethodPost, publicReviewerBrowserLogout, "", map[string]string{"Origin": publicReviewerOrigin}, http.StatusForbidden)
	callTLS(browser, http.MethodPost, publicReviewerBrowserLogout, "", map[string]string{"Origin": publicReviewerOrigin, "X-CSRF-Token": browserLogin.CSRFToken}, http.StatusNoContent)
	callTLS(browser, http.MethodGet, publicReviewerBrowserSession, "", nil, http.StatusForbidden)
	callTLS(native, http.MethodGet, publicReviewerBrowserSession, "", map[string]string{"Cookie": oldCookie}, http.StatusForbidden)
	callTLS(native, http.MethodGet, publicReviewerNativeSession, "", authorization, http.StatusOK)
	browserLogin = login(browser, "/api/v1", publicReviewerOrigin, reviewer.Email, http.StatusOK)
	if err := a.Store.DB.Model(&store.User{}).Where("user_id = ?", reviewer.ID).Update("email_verified_at", nil).Error; err != nil {
		t.Fatal("could not exercise reviewer eligibility loss")
	}
	callTLS(native, http.MethodGet, "/api/native/app/v1"+menus, "", authorization, http.StatusForbidden)
	callTLS(browser, http.MethodGet, "/api/v1"+shopping, "", nil, http.StatusForbidden)
	callTLS(native, http.MethodGet, publicReviewerNativeSession, "", authorization, http.StatusForbidden)
	callTLS(browser, http.MethodGet, publicReviewerBrowserSession, "", nil, http.StatusForbidden)
	if err := a.Store.DB.Model(&store.User{}).Where("user_id = ?", reviewer.ID).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
		t.Fatal("could not restore the synthetic account before testing policy withdrawal")
	}
	normalToken, err := a.Auth.Rotate(t.Context(), &reviewer.ID, "")
	if err != nil {
		t.Fatal("could not initialize ordinary password change")
	}
	const replacement = "Different fixture passphrase 2026!"
	if _, _, err := a.Auth.ChangePassword(t.Context(), reviewer.ID, normalToken, password, replacement); err != nil {
		t.Fatal("could not change the synthetic credentials")
	}
	callTLS(native, http.MethodGet, publicReviewerNativeSession, "", authorization, http.StatusForbidden)
	callTLS(browser, http.MethodGet, publicReviewerBrowserSession, "", nil, http.StatusForbidden)
	callTLS(native, http.MethodGet, "/api/native/app/v1/reviewer/profile", "", authorization, http.StatusForbidden)
	callTLS(browser, http.MethodPut, "/api/v1"+shopping, string(data), map[string]string{"Origin": publicReviewerOrigin, "X-CSRF-Token": browserLogin.CSRFToken}, http.StatusForbidden)

	password = replacement
	browserLogin = login(browser, "/api/v1", publicReviewerOrigin, reviewer.Email, http.StatusOK)
	nativeLogin = login(native, "/api/native/app/v1", "", reviewer.Email, http.StatusOK)
	authorization["Authorization"] = "Bearer " + nativeLogin.Token
	callTLS(browser, http.MethodGet, publicReviewerBrowserSession, "", nil, http.StatusOK)
	callTLS(native, http.MethodGet, publicReviewerNativeSession, "", authorization, http.StatusOK)

	if _, err := control.Change(t.Context(), PublicReviewerPermit{Instance: state.Instance, ExpectedRevision: 1}); err != nil {
		t.Fatal("could not withdraw the reviewer permit", err)
	}
	callTLS(browser, http.MethodPut, "/api/v1"+shopping, string(data), map[string]string{"Origin": publicReviewerOrigin, "X-CSRF-Token": browserLogin.CSRFToken}, http.StatusForbidden)
	callTLS(native, http.MethodPut, "/api/native/app/v1"+shopping, string(data), authorization, http.StatusForbidden)
	callTLS(native, http.MethodGet, "/api/native/app/v1"+menus, "", authorization, http.StatusForbidden)
}
