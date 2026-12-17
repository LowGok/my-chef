package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/domain"
	"github.com/LowGok/my-chef/internal/menus"
	"github.com/LowGok/my-chef/internal/providers"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicOrdinaryNativeSessionUsesVerifiedAccountAndCurrentPolicy(t *testing.T) {
	a, private := testAPI(t)
	ctx := t.Context()
	planner := &plannerRouteFixture{db: a.Store}
	a.Generator = planner
	a.Config.Verification = &auth.EmailVerification{}
	owner, err := a.Auth.Register(ctx, auth.Registration{
		Email: "native-owner@example.test", Username: "native-fixture", Password: "fixture native owner password",
		FirstName: "Native", LastName: "Fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.DB.Model(&owner).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
		t.Fatal(err)
	}
	const week = "2026-12-07"
	dinner := store.Meal{CreatorID: owner.ID, CreationDate: week, RecipeTitle: "Fixture dinner", ImageStatus: "unavailable"}
	if err := a.Store.DB.Create(&dinner).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	edge, assertion := publicReviewerEdgeFixture(t)
	entry := a.publicReviewerEntry(&publicReviewerSessions{}, edge)
	jwt := assertion(nil)
	callWithContext := func(callCtx context.Context, method, suffix, body, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(callCtx, method, nativeAppPrefix+suffix, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.19")
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		entry.ServeHTTP(w, r)
		return w
	}
	native := func(method, suffix, body, bearer string) *httptest.ResponseRecorder {
		return callWithContext(ctx, method, suffix, body, bearer)
	}

	anonymous := nativeReply(t, native(http.MethodPost, "session", `{"platform":"ios"}`, ""), http.StatusCreated)
	const signin = `{"email":"native-owner@example.test","password":"fixture native owner password"}`
	signed := nativeReply(t, native(http.MethodPost, "login", signin, anonymous.AccessToken), http.StatusOK)
	if got := native(http.MethodPost, "refresh", `{"refreshToken":"`+anonymous.RefreshToken+`"}`, ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("public anonymous family survived sign-in: %d", got.Code)
	}
	if got := native(http.MethodGet, "session", "", signed.AccessToken); got.Code != http.StatusOK ||
		!strings.Contains(got.Body.String(), "native-owner@example.test") {
		t.Fatalf("signed public account failed session lookup: %d", got.Code)
	}
	if got := native(http.MethodGet, "profile", "", signed.AccessToken); got.Code != http.StatusOK || got.Header().Get("X-MyChef-User") == "" {
		t.Fatalf("public profile lacked its verified owner: %d", got.Code)
	}
	if got := callNative(private, http.MethodGet, "/profile", "", signed.AccessToken); got.Code != http.StatusUnauthorized {
		t.Fatalf("private native API accepted the public bearer: %d", got.Code)
	}
	if got := native(http.MethodGet, "menus?from="+week+"&to=2026-12-14", "", signed.AccessToken); got.Code != http.StatusOK ||
		!strings.Contains(got.Body.String(), "Fixture dinner") {
		t.Fatalf("public native Meals failed: %d", got.Code)
	}
	if got := native(http.MethodGet, "recipes/"+strconv.FormatInt(dinner.ID, 10), "", signed.AccessToken); got.Code != http.StatusOK ||
		!strings.Contains(got.Body.String(), "Fixture dinner") {
		t.Fatalf("ordinary native recipe detail returned %d", got.Code)
	}
	plan := "planner-permissions/" + strings.Repeat("a", 32)
	const request = `{"input":{"dates":["2026-12-10"],"adults":2,"children":0,"maxMinutes":30,"budget":"low","region":"Belgium","creativity":2},"includeImages":false}`
	for _, step := range []struct {
		method, suffix, body string
		status               int
	}{
		{http.MethodPost, "/prepare", request, http.StatusOK},
		{http.MethodPost, "/allow", request[:len(request)-1] + `,"noticeRevision":"planner-v1"}`, http.StatusAccepted},
		{http.MethodGet, "", "", http.StatusOK},
		{http.MethodDelete, "", "", http.StatusOK},
		{http.MethodGet, "?fixture=1", "", http.StatusNotFound},
		{http.MethodPut, "", "", http.StatusNotFound},
	} {
		if got := native(step.method, plan+step.suffix, step.body, signed.AccessToken); got.Code != step.status {
			t.Fatalf("ordinary native planner %s %s returned %d, want %d", step.method, step.suffix, got.Code, step.status)
		}
	}
	if planner.admissions != 1 {
		t.Fatal("expected a single native planner admission after explicit permission")
	}
	generator, err := menus.New(a.Store, providers.Fixture{}, nil, menus.Options{RequirePlannerPermission: true})
	if err != nil {
		t.Fatal(err)
	}
	defer generator.Close()
	a.Generator = generator
	actualPlan := "planner-permissions/" + strings.Repeat("c", 32)
	const emptyFixtureWeek = "2026-12-14"
	actualRequest := strings.Replace(request, "2026-12-10", emptyFixtureWeek, 1)
	prepared := native(http.MethodPost, actualPlan+"/prepare", actualRequest, signed.AccessToken)
	var notice domain.PlannerNotice
	if prepared.Code != http.StatusOK || json.Unmarshal(prepared.Body.Bytes(), &notice) != nil || notice.State != "prepared" {
		t.Fatalf("public native planner could not prepare the fixture worker request: %d", prepared.Code)
	}
	actualAllow := actualRequest[:len(actualRequest)-1] + `,"noticeRevision":"` + notice.NoticeRevision + `"}`
	if got := native(http.MethodPost, actualPlan+"/allow", actualAllow, signed.AccessToken); got.Code != http.StatusAccepted {
		t.Fatalf("explicit consent did not admit the fixture worker: %d %s", got.Code, got.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		response := native(http.MethodGet, actualPlan, "", signed.AccessToken)
		var status domain.PlannerRequestStatus
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &status) != nil {
			t.Fatalf("synthetic planner status unavailable: %d", response.Code)
		}
		if status.State == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("synthetic public planner did not complete: %s", response.Body.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	sawProvider := make(chan struct{})
	connectionClosed := make(chan struct{})
	providerFixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
		close(sawProvider)
		<-r.Context().Done()
		close(connectionClosed)
	}))
	defer providerFixture.Close()
	remote, err := providers.NewRemote(
		providers.Credentials{APIKey: "fixture", RecipeModel: "recipes", ImageModel: "images"},
		providers.RemoteOptions{RequirePlannerDispatch: true, Endpoint: providerFixture.URL, Client: providerFixture.Client()},
	)
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := menus.New(a.Store, remote, nil, menus.Options{RequirePlannerPermission: true})
	if err != nil {
		t.Fatal(err)
	}
	defer blocked.Close()
	a.Generator = blocked
	stalledPlan := "planner-permissions/" + strings.Repeat("d", 32)
	stalledRequest := strings.Replace(request, "2026-12-10", "2026-12-21", 1)
	prepared = native(http.MethodPost, stalledPlan+"/prepare", stalledRequest, signed.AccessToken)
	if prepared.Code != http.StatusOK || json.Unmarshal(prepared.Body.Bytes(), &notice) != nil {
		t.Fatalf("public native planner could not prepare the stalled fixture: %d", prepared.Code)
	}
	stalledAllow := stalledRequest[:len(stalledRequest)-1] + `,"noticeRevision":"` + notice.NoticeRevision + `"}`
	if got := native(http.MethodPost, stalledPlan+"/allow", stalledAllow, signed.AccessToken); got.Code != http.StatusAccepted {
		t.Fatalf("public native planner could not admit the stalled fixture: %d", got.Code)
	}
	select {
	case <-sawProvider:
	case <-time.After(5 * time.Second):
		t.Fatal("synthetic provider did not receive the approved request")
	}
	cancelCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	cancelled := make(chan *httptest.ResponseRecorder, 1)
	bearer := signed.AccessToken
	go func() {
		cancelled <- callWithContext(cancelCtx, http.MethodDelete, stalledPlan, "", bearer)
	}()
	select {
	case response := <-cancelled:
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "cancelled") {
			t.Fatalf("ordinary planner cancellation was not persisted: %d %s", response.Code, response.Body.String())
		}
	case <-cancelCtx.Done():
		t.Fatal("ordinary planner cancellation missed its deadline while the provider withheld its response")
	}
	select {
	case <-connectionClosed:
	case <-time.After(time.Second):
		t.Fatal("the stalled provider connection survived cancellation")
	}
	if got := native(http.MethodGet, stalledPlan, "", signed.AccessToken); got.Code != http.StatusOK ||
		!strings.Contains(got.Body.String(), "cancelled") {
		t.Fatalf("ordinary planner did not read back the persisted cancellation: %d", got.Code)
	}
	const shoppingPath = "shopping/" + week
	readShopping := func(bearer string) domain.ShoppingList {
		t.Helper()
		var list domain.ShoppingList
		response := native(http.MethodGet, shoppingPath, "", bearer)
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &list) != nil {
			t.Fatalf("public native Shopping read failed: %d", response.Code)
		}
		return list
	}
	list := readShopping(signed.AccessToken)
	list.Items = append(list.Items, domain.ShoppingItem{ID: "fixture-oats", Name: "Fixture oats", State: "buy", Manual: true})
	update, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	wrote := native(http.MethodPut, shoppingPath, string(update), signed.AccessToken)
	if wrote.Code != http.StatusOK {
		t.Fatalf("public native Shopping save failed: %d", wrote.Code)
	}
	var saved domain.ShoppingList
	if err := json.Unmarshal(wrote.Body.Bytes(), &saved); err != nil || saved.Revision != list.Revision+1 {
		t.Fatal("public native Shopping did not commit a new revision", err)
	}
	rotated := nativeReply(t, native(http.MethodPost, "refresh", `{"refreshToken":"`+signed.RefreshToken+`"}`, ""), http.StatusOK)
	if got := native(http.MethodGet, "session", "", signed.AccessToken); got.Code != http.StatusUnauthorized {
		t.Fatalf("public refresh retained the previous bearer: %d", got.Code)
	}
	reloaded := readShopping(rotated.AccessToken)
	if reloaded.Revision != saved.Revision || len(reloaded.Items) != 1 || reloaded.Items[0].Name != "Fixture oats" {
		t.Fatal("public native Shopping edit did not survive fresh credentials")
	}
	if got := native(http.MethodPost, "logout", "", rotated.AccessToken); got.Code != http.StatusNoContent {
		t.Fatalf("public native logout failed: %d", got.Code)
	}

	// Admit a second verified session so withdrawal is tested with a live token.
	anonymous = nativeReply(t, native(http.MethodPost, "session", `{"platform":"android"}`, ""), http.StatusCreated)
	signed = nativeReply(t, native(http.MethodPost, "login", signin, anonymous.AccessToken), http.StatusOK)
	reloaded.Items[0].Name = "Attempted after withdrawal"
	update, err = json.Marshal(reloaded)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 1, false, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := native(http.MethodGet, plan, "", signed.AccessToken); got.Code < http.StatusBadRequest {
		t.Fatalf("withdrawn native planner status returned %d", got.Code)
	}
	if got := native(http.MethodPut, shoppingPath, string(update), signed.AccessToken); got.Code != http.StatusForbidden {
		t.Fatalf("withdrawn native Shopping save returned %d", got.Code)
	}
	persisted, err := a.Store.Shopping(ctx, owner.ID, week)
	if err != nil || persisted.Revision != saved.Revision || len(persisted.Items) != 1 || persisted.Items[0].Name != "Fixture oats" {
		t.Fatal("withdrawal changed the previously committed Shopping edit", err)
	}
}

func TestPublicOrdinaryPlanningUsesOwnerTimezoneAndProductionEntitlement(t *testing.T) {
	a, private := testAPI(t)
	ctx := t.Context()
	a.Config.Verification = &auth.EmailVerification{}
	path := filepath.Join(t.TempDir(), "premium.lifecycle")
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
	journal, err := lifecycle.StartPremiumRuntime(ctx, a.Store)
	if err != nil {
		t.Fatal(err)
	}
	subscriber := &PublicSubscriberBilling{journal: journal}
	a.Config.Planning = &store.PlanningPolicy{HouseholdZone: store.ConfirmedPlanningZone, Entitlements: subscriber.Entitlements()}
	generator, err := menus.New(a.Store, providers.Fixture{}, nil, menus.Options{RequirePlannerPermission: true, Planning: a.Config.Planning})
	if err != nil {
		t.Fatal(err)
	}
	defer generator.Close()
	a.Generator = generator
	if _, err := a.Store.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	edge, assertion := publicReviewerEdgeFixture(t)
	entry := a.publicReviewerEntry(&publicReviewerSessions{}, edge)
	jwt := assertion(nil)
	call := func(method, suffix, body, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, method, nativeAppPrefix+suffix, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		r.Header.Set(publicReviewerClientIPHeader, "192.0.2.19")
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		entry.ServeHTTP(w, r)
		return w
	}
	for _, fixture := range []struct {
		name        string
		environment billing.Environment
		premium     bool
	}{
		{"planning-free", billing.Sandbox, false},
		{"planning-premium", billing.Production, true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			const password = "A synthetic planning fixture 2026!"
			email := fixture.name + "@example.test"
			owner, err := a.Auth.Register(ctx, auth.Registration{
				Email: email, Username: fixture.name, Password: password, FirstName: "Planning", LastName: "Fixture",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Store.DB.Model(&owner).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
				t.Fatal(err)
			}
			profile, err := a.Store.AccountProfile(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			attempt, err := journal.Reserve(ctx, profile.AccountInstance, fixture.environment, billing.Apple, billing.Monthly, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := journal.Launch(ctx, attempt, now); err != nil {
				t.Fatal(err)
			}
			if err := journal.Fulfil(ctx, billing.VerifiedPeriod{
				Store: billing.Apple, Environment: fixture.environment, Binding: attempt.Binding,
				Subscription: "synthetic-" + fixture.name, Transaction: "paid-" + fixture.name,
				Interval: billing.Monthly, StartsAt: now, PaidThrough: now.Add(time.Hour), ObservedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			anonymous := nativeReply(t, call(http.MethodPost, "session", `{"platform":"ios"}`, ""), http.StatusCreated)
			credentials, _ := json.Marshal(map[string]string{"email": email, "password": password})
			session := nativeReply(t, call(http.MethodPost, "login", string(credentials), anonymous.AccessToken), http.StatusOK)
			read := func(w *httptest.ResponseRecorder) store.PlanningStatus {
				t.Helper()
				var status store.PlanningStatus
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &status) != nil {
					t.Fatalf("ordinary planning returned %d %s", w.Code, w.Body.String())
				}
				return status
			}
			if status := read(call(http.MethodGet, "planning", "", session.AccessToken)); status.Zone != "" {
				t.Fatal("an unconfirmed zone was invented")
			}
			privateAnonymous := nativeReply(t, callNative(private, http.MethodPost, "/session", `{"platform":"ios"}`, ""), http.StatusCreated)
			privateSession := nativeReply(t, callNative(private, http.MethodPost, "/login", string(credentials), privateAnonymous.AccessToken), http.StatusOK)
			if got := call(http.MethodPut, "planning/zone", `{"zone":"UTC"}`, privateSession.AccessToken); got.Code != http.StatusUnauthorized {
				t.Fatalf("ordinary planning accepted a Preview identity: %d", got.Code)
			}
			if got := call(http.MethodPut, "planning/zone?userId=1", `{"zone":"UTC"}`, session.AccessToken); got.Code != http.StatusNotFound {
				t.Fatalf("zone write admitted a query: %d", got.Code)
			}
			status := read(call(http.MethodPut, "planning/zone", `{"zone":"Europe/Brussels"}`, session.AccessToken))
			if status.Zone != "Europe/Brussels" || status.Premium != fixture.premium || (status.LastWeek > status.FirstWeek) != fixture.premium {
				t.Fatalf("incorrect owner calendar: %+v", status)
			}
			if got := read(call(http.MethodGet, "planning", "", session.AccessToken)); got != status {
				t.Fatalf("saved timezone was not retained: %+v", got)
			}
			if got := call(http.MethodGet, "shopping/"+status.FirstWeek, "", session.AccessToken); got.Code != http.StatusOK {
				t.Fatalf("calendar did not unblock native Shopping: %d", got.Code)
			}
			if got := call(http.MethodPost, "recipes/1/correction", `{}`, session.AccessToken); got.Code != http.StatusNotFound {
				t.Fatalf("unguarded direct correction entered ordinary public routes: %d", got.Code)
			}
		})
	}
}
