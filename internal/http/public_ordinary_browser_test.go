package httpapi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/domain"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicOrdinaryBrowserLoginKeepsSessionsInTheirLane(t *testing.T) {
	a, private := testAPI(t)
	planner := &plannerRouteFixture{db: a.Store}
	a.Generator = planner
	edge, assertion := publicReviewerEdgeFixture(t)
	entry := a.publicReviewerEntry(&publicReviewerSessions{}, edge)
	jwt := assertion(nil)
	const address = "192.0.2.12"
	const path = "/api/v1/session"
	const cookieName = "__Host-mychef_public_session"
	const credentials = `{"email":"ordinary@example.test","password":"fixture ordinary password"}`
	customer, err := a.Auth.Register(t.Context(), auth.Registration{
		Email: "ordinary@example.test", Username: "ordinary", Password: "fixture ordinary password",
		FirstName: "Ordinary", LastName: "Fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.DB.Model(&customer).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
		t.Fatal(err)
	}
	const week = "2026-12-07"
	const menus = "/api/v1/menus?from=" + week + "&to=2026-12-14"
	const shopping = "/api/v1/shopping/" + week
	menu := store.MenuRecord{UserID: customer.ID, CreatedUnix: time.Now().Unix()}
	if err := a.Store.DB.Create(&menu).Error; err != nil {
		t.Fatal(err)
	}
	dinner := store.Meal{
		CreatorID: customer.ID, MenuID: &menu.ID, CreationDate: week, RecipeTitle: "Fixture browser dinner", ImageStatus: "unavailable",
	}
	if err := a.Store.DB.Create(&dinner).Error; err != nil {
		t.Fatal(err)
	}
	other, err := a.Auth.Register(t.Context(), auth.Registration{
		Email: "withheld@example.test", Username: "withheld", Password: "fixture withheld password",
		FirstName: "Withheld", LastName: "Fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherRecipe := store.Meal{CreatorID: other.ID, CreationDate: week, RecipeTitle: "Other account dinner", ImageStatus: "unavailable"}
	if err := a.Store.DB.Create(&otherRecipe).Error; err != nil {
		t.Fatal(err)
	}
	privateToken, err := a.Auth.Rotate(t.Context(), &customer.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body, origin string, cookie *http.Cookie, preflight bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host, r.TLS = "mychef.dev", &tls.ConnectionState{}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		r.Header.Set(publicReviewerClientIPHeader, address)
		if cookie != nil {
			r.AddCookie(cookie)
			if preflight {
				r.Header.Set("X-CSRF-Token", auth.CSRF(cookie.Value))
			}
		}
		w := httptest.NewRecorder()
		entry.ServeHTTP(w, r)
		return w
	}
	open := func(expected int64, active bool) {
		t.Helper()
		if _, err := a.Store.SetPublicNativeIdentityPolicy(t.Context(), expected, active, 0, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	publicCookie := func(w *httptest.ResponseRecorder, status int) *http.Cookie {
		t.Helper()
		if w.Code != status || len(w.Result().Cookies()) != 1 {
			t.Fatalf("public session returned %d and %d cookies, want %d and one cookie",
				w.Code, len(w.Result().Cookies()), status)
		}
		c := w.Result().Cookies()[0]
		if c.Name != cookieName || !c.Secure || !c.HttpOnly || c.Domain != "" ||
			c.Path != "/" || c.SameSite != http.SameSiteLaxMode {
			t.Fatal("public cookie lost its host-only secure boundary")
		}
		return c
	}

	open(0, true)
	stolenPrivate := &http.Cookie{Name: cookieName, Value: privateToken}
	bootstrap := request(http.MethodGet, path, "", "", stolenPrivate, false)
	anonymous := publicCookie(bootstrap, http.StatusOK)
	var session struct{ User any }
	if json.Unmarshal(bootstrap.Body.Bytes(), &session) != nil || session.User != nil ||
		anonymous.Value == privateToken {
		t.Fatal("private session replay produced public user authority")
	}
	if _, err := a.Auth.Load(t.Context(), anonymous.Value); !errors.Is(err, auth.ErrSession) {
		t.Fatal("default browser authority accepted a public cookie")
	}

	login := func(origin string, cookie *http.Cookie, csrf bool) *httptest.ResponseRecorder {
		return request(http.MethodPost, "/api/v1/login", credentials, origin, cookie, csrf)
	}
	if w := login("https://elsewhere.test", anonymous, true); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login returned %d", w.Code)
	}
	if w := login(publicReviewerOrigin, anonymous, false); w.Code != http.StatusForbidden {
		t.Fatalf("login without CSRF returned %d", w.Code)
	}
	signed := publicCookie(login(publicReviewerOrigin, anonymous, true), http.StatusOK)
	if signed.Value == anonymous.Value {
		t.Fatal("public credential exchange reused anonymous authority")
	}
	if w := call(private, http.MethodGet, "/api/v1/profile", "", signed.Value, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("private browser profile accepted the public credential: %d", w.Code)
	}
	if w := request(http.MethodGet, path, "", "", signed, false); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), "ordinary@example.test") {
		t.Fatalf("public browser did not recover its own signed-in profile: %d", w.Code)
	}
	if w := request(http.MethodGet, menus, "", "", anonymous, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous browser Meals returned %d", w.Code)
	}
	if w := request(http.MethodGet, menus, "", "", signed, false); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), "Fixture browser dinner") {
		t.Fatalf("public browser Meals lost its own plans: %d", w.Code)
	}
	plan := "/api/v1/planner-permissions/" + strings.Repeat("b", 32)
	const intent = `{"input":{"dates":["2026-12-10"],"adults":2,"children":0,"maxMinutes":30,"budget":"low","region":"Belgium","creativity":2},"includeImages":false}`
	allow := intent[:len(intent)-1] + `,"noticeRevision":"planner-v1"}`
	for _, step := range []struct {
		method, suffix, body string
		csrf                 bool
		status               int
	}{
		{http.MethodPost, "/prepare", intent, false, http.StatusForbidden},
		{http.MethodPost, "/allow", allow, true, http.StatusConflict},
		{http.MethodPost, "/prepare", intent, true, http.StatusOK},
		{http.MethodDelete, "", "", true, http.StatusOK},
		{http.MethodPost, "/allow", allow, true, http.StatusConflict},
	} {
		w := request(step.method, plan+step.suffix, step.body, publicReviewerOrigin, signed, step.csrf)
		if w.Code != step.status {
			t.Fatalf("ordinary browser planner %s %s returned %d, want %d", step.method, step.suffix, w.Code, step.status)
		}
	}
	if planner.admissions != 0 {
		t.Fatal("declining the planner admitted a provider operation")
	}
	for _, detail := range []string{"/api/v1/menus/" + strconv.FormatInt(menu.ID, 10), "/api/v1/recipes/" + strconv.FormatInt(dinner.ID, 10)} {
		if w := request(http.MethodGet, detail, "", "", signed, false); w.Code != http.StatusOK ||
			!strings.Contains(w.Body.String(), "Fixture browser dinner") {
			t.Fatalf("ordinary browser meal detail returned %d", w.Code)
		}
		if w := request(http.MethodGet, detail+"?fixture=1", "", "", signed, false); w.Code != http.StatusNotFound {
			t.Fatalf("meal detail accepted an unexpected query: %d", w.Code)
		}
	}
	if w := request(http.MethodGet, "/api/v1/recipes/"+strconv.FormatInt(otherRecipe.ID, 10), "", "", signed, false); w.Code != http.StatusNotFound {
		t.Fatalf("meal detail exposed another account: %d", w.Code)
	}
	readShopping := func() domain.ShoppingList {
		t.Helper()
		var list domain.ShoppingList
		w := request(http.MethodGet, shopping, "", "", signed, false)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil {
			t.Fatalf("browser Shopping returned %d", w.Code)
		}
		return list
	}
	list := readShopping()
	list.Items = append(list.Items, domain.ShoppingItem{ID: "fixture-browser-oats", Name: "Fixture oats", State: "buy", Manual: true})
	update, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		origin string
		csrf   bool
	}{
		{"foreign origin", "https://elsewhere.test", true},
		{"missing CSRF", publicReviewerOrigin, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if w := request(http.MethodPut, shopping, string(update), tc.origin, signed, tc.csrf); w.Code != http.StatusForbidden {
				t.Fatalf("Shopping write returned %d", w.Code)
			}
		})
	}
	if w := request(http.MethodPut, shopping+"?fixture=1", string(update), publicReviewerOrigin, signed, true); w.Code != http.StatusNotFound {
		t.Fatalf("Shopping accepted an unexpected query: %d", w.Code)
	}
	if w := request(http.MethodPut, shopping, string(update), publicReviewerOrigin, signed, true); w.Code != http.StatusOK {
		t.Fatalf("same-origin Shopping write returned %d", w.Code)
	}
	if w := request(http.MethodPut, shopping, string(update), publicReviewerOrigin, signed, true); w.Code != http.StatusConflict {
		t.Fatalf("stale Shopping write returned %d", w.Code)
	}
	saved := readShopping()
	if saved.Revision != list.Revision+1 || len(saved.Items) != 1 || saved.Items[0].ID != "fixture-browser-oats" {
		t.Fatal("browser Shopping did not persist its revisioned edit")
	}
	if w := request(http.MethodPost, "/api/v1/logout", "", publicReviewerOrigin, signed, true); w.Code != http.StatusNoContent {
		t.Fatalf("public logout returned %d", w.Code)
	}
	if w := request(http.MethodPost, "/api/v1/logout", "", publicReviewerOrigin, signed, true); w.Code != http.StatusUnauthorized {
		t.Fatalf("public logout did not revoke the server session: %d", w.Code)
	}

	anonymous = publicCookie(request(http.MethodGet, path, "", "", nil, false), http.StatusOK)
	signed = publicCookie(login(publicReviewerOrigin, anonymous, true), http.StatusOK)
	open(1, false)
	if w := request(http.MethodGet, path, "", "", signed, false); w.Code != http.StatusNotFound {
		t.Fatalf("withdrawn browser returned %d", w.Code)
	}
	if w := request(http.MethodGet, menus, "", "", signed, false); w.Code != http.StatusForbidden {
		t.Fatalf("withdrawn browser Meals returned %d", w.Code)
	}
	if w := request(http.MethodPut, shopping, string(update), publicReviewerOrigin, signed, true); w.Code != http.StatusForbidden {
		t.Fatalf("withdrawn browser Shopping returned %d", w.Code)
	}
	open(2, true)
	reopened := request(http.MethodGet, path, "", "", signed, false)
	if c := publicCookie(reopened, http.StatusOK); c.Value == signed.Value ||
		strings.Contains(reopened.Body.String(), "ordinary@example.test") {
		t.Fatal("new public policy restored authority to an old browser cookie")
	}
	if old, err := a.Auth.Load(t.Context(), privateToken); err != nil || old.UserID == nil || *old.UserID != customer.ID {
		t.Fatal("public policy changes revoked an original private browser session")
	}
}

func TestPublicOrdinaryBrowserCoreLimitsTrustedClientAndAccount(t *testing.T) {
	a, private := testAPI(t)
	policy, err := a.Store.SetPublicNativeIdentityPolicy(t.Context(), 0, true, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	public := auth.WithPublicBrowserPolicy(t.Context(), policy.Revision)
	makeSession := func(name string) (string, int64) {
		t.Helper()
		user, err := a.Auth.Register(t.Context(), auth.Registration{
			Email: name + "@example.test", Username: name, Password: "fixture ordinary password",
			FirstName: "Ordinary", LastName: "Fixture",
		})
		if err != nil {
			t.Fatal(err)
		}
		token, err := a.Auth.Rotate(public, &user.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		return token, user.ID
	}
	first, id := makeSession("first-core")
	second, _ := makeSession("second-core")
	preview, err := a.Auth.Rotate(t.Context(), &id, "")
	if err != nil {
		t.Fatal(err)
	}
	edge, assertion := publicReviewerEdgeFixture(t)
	entry := a.publicReviewerEntry(&publicReviewerSessions{}, edge)
	jwt := assertion(nil)
	const menus = "/api/v1/menus?from=2026-12-07&to=2026-12-14"
	const shopping = "/api/v1/shopping/2026-12-07"
	const sourceA = "192.0.2.11"
	const sourceB = "192.0.2.12"
	request := func(path, token, source string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		r.Header.Set(publicReviewerClientIPHeader, source)
		r.AddCookie(&http.Cookie{Name: publicBrowserSessionCookie, Value: token})
		w := httptest.NewRecorder()
		entry.ServeHTTP(w, r)
		if w.Code != want || (want == http.StatusTooManyRequests && w.Header().Get("Retry-After") != "60") {
			t.Fatalf("ordinary browser core returned %d, want %d", w.Code, want)
		}
	}
	for range 60 {
		request(menus, first, sourceA, http.StatusOK)
	}
	request(shopping, first, sourceA, http.StatusTooManyRequests)
	request(menus, first, sourceB, http.StatusTooManyRequests)
	request(menus, second, sourceA, http.StatusTooManyRequests)
	request(menus, second, sourceB, http.StatusOK)
	native := func(method, path, body, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		r.Header.Set(publicReviewerClientIPHeader, sourceA)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		entry.ServeHTTP(w, r)
		return w
	}
	anonymous := nativeReply(t, native(http.MethodPost, nativeAppPrefix+"session", `{"platform":"android"}`, ""), http.StatusCreated)
	signed := nativeReply(t, native(http.MethodPost, nativeAppPrefix+"login",
		`{"email":"first-core@example.test","password":"fixture ordinary password"}`, anonymous.AccessToken), http.StatusOK)
	if w := native(http.MethodGet, nativeAppPrefix+strings.TrimPrefix(menus, "/api/v1/"), "", signed.AccessToken); w.Code != http.StatusOK {
		t.Fatalf("ordinary browser limits affected native access: %d", w.Code)
	}
	if w := call(private, http.MethodGet, menus, "", preview, "", ""); w.Code != http.StatusOK {
		t.Fatalf("ordinary public limits changed Preview access: %d", w.Code)
	}
}

func TestPublicOrdinaryLimiterCapacityDoesNotAffectOtherTransports(t *testing.T) {
	browser := requestContext{PublicBrowser: true}
	native := requestContext{Native: true, NativeLane: store.PublicNativeLane}
	private := requestContext{Native: true, NativeLane: "preview"}
	for _, tc := range []struct {
		name     string
		full     requestContext
		isolated requestContext
	}{
		{"browser", browser, native},
		{"native", native, browser},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &API{}
			request := func(caller requestContext, key string) bool {
				r := httptest.NewRequest(http.MethodGet, "/fixture", nil)
				r = r.WithContext(context.WithValue(r.Context(), contextKey{}, caller))
				return a.throttle(httptest.NewRecorder(), r, key, 60)
			}
			for i := range 10000 {
				if !request(tc.full, "fixture:"+strconv.Itoa(i)) {
					t.Fatal("public limiter rejected a fresh key before capacity")
				}
			}
			if request(tc.full, "overflow") {
				t.Fatal("full public limiter accepted overflow")
			}
			if !request(tc.isolated, "fresh") || !request(private, "fresh") {
				t.Fatal("public table capacity blocked another transport")
			}
		})
	}
}
