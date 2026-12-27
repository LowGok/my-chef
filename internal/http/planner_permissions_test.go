package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/domain"
	"github.com/LowGok/my-chef/internal/menus"
	"github.com/LowGok/my-chef/internal/providers"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPlannerPermissionHTTPRecoversLostReply(t *testing.T) {
	api, _ := testAPI(t)
	fixture := &plannerRouteFixture{db: api.Store}
	api.Generator = fixture
	h := api.Handler(nil)
	anonymous := sessionCookie(t, call(h, "GET", "/api/v1/session", "", "", "", ""))
	register := call(h, "POST", "/api/v1/register", `{"email":"planner@test.invalid","password":"Planners!20261209","username":"planner","firstName":"Test","lastName":"Planner"}`,
		anonymous, auth.CSRF(anonymous), api.Config.Origin)
	if register.Code != http.StatusCreated {
		t.Fatal(register.Body.String())
	}
	token := sessionCookie(t, register)
	route := "/api/v1/planner-permissions/" + strings.Repeat("a", 32)
	input := `{"input":{"dates":["2026-12-10"],"adults":2,"children":0,"maxMinutes":30,"budget":"low","region":"Belgium","creativity":2},"includeImages":false}`
	allow := input[:len(input)-1] + `,"noticeRevision":"planner-v1"}`
	browser := func(method, path, body string, status int, contains string) {
		t.Helper()
		response := call(h, method, path, body, token, auth.CSRF(token), api.Config.Origin)
		if response.Code != status || !strings.Contains(response.Body.String(), contains) {
			t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
		}
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("private response was cacheable: %s %s", method, path)
		}
	}
	browser("POST", route+"/prepare", input, 200, "planner-v1")
	browser("POST", route+"/allow", strings.Replace(allow, "planner-v1", "stale-notice", 1), 409, "planner_permission")
	browser("POST", route+"/allow", strings.Replace(allow, "Belgium", "France", 1), 409, "planner_permission")
	browser("POST", route+"/allow", allow, 202, "admitted")
	browser("GET", route, "", 200, "admitted")
	browser("POST", route+"/allow", allow, 409, "planner_permission")
	browser("DELETE", route, "", 200, "cancelled")
	browser("GET", route, "", 200, "cancelled")
	native := nativeFixtureLogin(t, api, h)
	nativeRoute := strings.TrimPrefix(route, "/api/v1")
	if response := callNative(h, "GET", nativeRoute, "", native.AccessToken); response.Code != 409 {
		t.Fatalf("independent native account could read browser permission: %d", response.Code)
	}
	for _, request := range []struct {
		method, suffix, body string
		code                 int
	}{
		{"POST", "/prepare", input, 200},
		{"POST", "/allow", allow, 202},
		{"GET", "", "", 200},
		{"DELETE", "", "", 200},
	} {
		response := callNative(h, request.method, nativeRoute+request.suffix, request.body, native.AccessToken)
		if response.Code != request.code || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("native %s %s: %d %s", request.method, request.suffix, response.Code, response.Body.String())
		}
	}
	if fixture.admissions != 2 {
		t.Fatalf("admission count = %d, want 2", fixture.admissions)
	}
	secondRoute := strings.Replace(route, strings.Repeat("a", 32), strings.Repeat("b", 32), 1)
	browser("POST", secondRoute+"/prepare", input, 200, "prepared")
	browser("DELETE", secondRoute, "", 200, "cancelled")
	browser("POST", secondRoute+"/allow", allow, 409, "planner_permission")
}

type plannerRouteFixture struct {
	db         *store.Store
	admissions int
}

func (f *plannerRouteFixture) Status(context.Context, int64, int64) (domain.Operation, error) {
	return domain.Operation{}, fmt.Errorf("legacy status unexpected")
}

func (f *plannerRouteFixture) Start(context.Context, int64, string, domain.MenuInput) (domain.Operation, error) {
	return domain.Operation{}, fmt.Errorf("legacy start unexpected")
}

func plannerFixtureScope(input domain.MenuInput, revision string) store.PlannerPermissionScope {
	payload, _ := json.Marshal(input)
	return store.PlannerPermissionScope{
		NoticeRevision: revision, FieldsDigest: sha256.Sum256(payload), Recipients: "gemini", Stages: store.PlannerStageText,
	}
}

func (f *plannerRouteFixture) PreparePlanner(ctx context.Context, key store.PlannerPermissionKey, _ store.PersonalActor, input domain.MenuInput, _ bool) (domain.PlannerNotice, error) {
	scope := plannerFixtureScope(input, "planner-v1")
	stored, err := f.db.PreparePlannerPermission(ctx, key, scope, time.Minute, time.Now)
	return domain.PlannerNotice{State: string(stored.State), NoticeRevision: scope.NoticeRevision, Deadline: stored.Deadline}, err
}

func (f *plannerRouteFixture) AllowPlanner(ctx context.Context, key store.PlannerPermissionKey, _ store.PersonalActor, input domain.MenuInput, _ bool, notice string) (domain.PlannerRequestStatus, error) {
	stored, err := f.db.AdmitPlannerPermission(ctx, key, plannerFixtureScope(input, notice), time.Now)
	if err == nil {
		f.admissions++
	}
	return plannerFixtureStatus(stored), err
}

func (f *plannerRouteFixture) PlannerStatus(ctx context.Context, key store.PlannerPermissionKey) (domain.PlannerRequestStatus, error) {
	stored, err := f.db.PlannerPermissionStatus(ctx, key, time.Now)
	return plannerFixtureStatus(stored), err
}

func (f *plannerRouteFixture) CancelPlanner(ctx context.Context, key store.PlannerPermissionKey) (domain.PlannerRequestStatus, error) {
	stored, err := f.db.CancelPlannerPermission(ctx, key, time.Now)
	return plannerFixtureStatus(stored), err
}

func plannerFixtureStatus(stored store.PlannerPermission) domain.PlannerRequestStatus {
	return domain.PlannerRequestStatus{State: string(stored.State), Deadline: &stored.Deadline}
}

func TestPlannerPermissionLoopbackDispatch(t *testing.T) {
	var calls atomic.Int32
	reached := make(chan struct{}, 10)
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		reached <- struct{}{}
	}))
	defer loopback.Close()
	api, _ := testAPI(t)
	provider, err := providers.NewRemote(
		providers.Credentials{APIKey: "fixture", RecipeModel: "recipes", ImageModel: "images"},
		providers.RemoteOptions{Endpoint: loopback.URL, Client: loopback.Client(), RequirePlannerDispatch: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	service, err := menus.New(api.Store, provider, nil, menus.Options{RequirePlannerPermission: true})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	api.Generator = service
	h := api.Handler(nil)
	anonymous := sessionCookie(t, call(h, "GET", "/api/v1/session", "", "", "", ""))
	user := call(h, "POST", "/api/v1/register",
		`{"email":"loopback@test.invalid","password":"Planners!20261209","username":"loopback","firstName":"Test","lastName":"Planner"}`,
		anonymous, auth.CSRF(anonymous), api.Config.Origin)
	if user.Code != http.StatusCreated {
		t.Fatal(user.Body.String())
	}
	token := sessionCookie(t, user)
	browser := func(method, path, body string, status int) {
		t.Helper()
		response := call(h, method, path, body, token, auth.CSRF(token), api.Config.Origin)
		if response.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
		}
	}
	declined := "/api/v1/planner-permissions/" + strings.Repeat("c", 32)
	allowed := "/api/v1/planner-permissions/" + strings.Repeat("d", 32)
	input := `{"input":{"dates":["2026-12-10"],"adults":2,"children":0,"maxMinutes":30,"budget":"low","region":"Belgium","creativity":2}}`
	allow := input[:len(input)-1] + `,"noticeRevision":"planner-v1"}`
	browser("POST", "/api/v1/generations", `{"dates":["2026-12-10"],"adults":2,"children":0,"maxMinutes":30,"budget":"low","region":"Belgium","creativity":2}`, 409)
	browser("POST", declined+"/prepare", input, 200)
	browser("DELETE", declined, "", 200)
	browser("POST", declined+"/allow", allow, 409)
	if calls.Load() != 0 {
		t.Fatalf("decline or legacy request reached loopback: %d", calls.Load())
	}
	browser("POST", allowed+"/prepare", input, 200)
	browser("POST", allowed+"/allow", allow, 202)
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("approved request did not reach loopback")
	}
	browser("POST", allowed+"/allow", allow, 409)
	if calls.Load() != 1 {
		t.Fatalf("approved request reached loopback %d times", calls.Load())
	}
}

func TestPlannerCorrectionPermissionPreservesFreeAllowance(t *testing.T) {
	api, _, account, token := lifecycleHTTPFixture(t)
	if err := api.Store.DB.Model(&account).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	policy := &store.PlanningPolicy{
		HouseholdZone: store.ConfirmedPlanningZone,
		Now:           func() time.Time { return time.Date(2026, 11, 19, 16, 0, 0, 0, time.UTC) },
	}
	service, err := menus.New(api.Store, providers.Fixture{}, nil, menus.Options{RequirePlannerPermission: true, Planning: policy})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	api.Generator, api.Config.Planning = service, policy
	handler := api.Handler(nil)
	request := func(method, path, body string, status int, contains string) string {
		t.Helper()
		w := call(handler, method, path, body, token, auth.CSRF(token), api.Config.Origin)
		if w.Code != status || !strings.Contains(w.Body.String(), contains) {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	request("PUT", "/api/v1/planning/zone", `{"zone":"Europe/Brussels"}`, 200, "Europe/Brussels")
	var meals []store.Meal
	for _, day := range []string{"2026-11-16", "2026-11-17", "2026-11-20"} {
		meal := store.Meal{CreatorID: account.ID, CreationDate: day, RecipeTitle: "Incomplete dinner",
			Instructions: store.Ptr("[]"), ImageStatus: "ready"}
		if err := api.Store.DB.Create(&meal).Error; err != nil {
			t.Fatal(err)
		}
		meals = append(meals, meal)
	}
	wait := func(raw string) {
		t.Helper()
		var accepted domain.PlannerRequestStatus
		if err := json.Unmarshal([]byte(raw), &accepted); err != nil || accepted.Operation == nil {
			t.Fatalf("admission returned no operation: %v", err)
		}
		id, err := strconv.ParseInt(accepted.Operation.ID, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			result, err := service.Status(ctx, account.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			switch result.Status {
			case "succeeded":
				return
			case "failed":
				t.Fatalf("approved operation failed: %+v", result)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("approved operation did not finish")
	}
	object := `{"input":{"dates":["2026-11-16"],"adults":2,"children":0,"maxMinutes":30,"budget":"low","region":"Belgium","creativity":2,"replaceExisting":true}}`
	base := "/api/v1/planner-permissions/"
	replacement := base + strings.Repeat("a", 32)
	request("POST", replacement+"/prepare", object, 200, "planner-v1")
	wait(request("POST", replacement+"/allow", object[:len(object)-1]+`,"noticeRevision":"planner-v1"}`, 202, "admitted"))
	request("POST", "/api/v1/recipes/"+strconv.FormatInt(meals[1].ID, 10)+"/correction", "{}", 409, "planner_permission")
	correction := base + strings.Repeat("b", 32)
	prepare := fmt.Sprintf(`{"correctionMealId":"%d"}`, meals[1].ID)
	request("POST", correction+"/prepare", object[:len(object)-1]+fmt.Sprintf(`,"correctionMealId":"%d"}`, meals[1].ID), 400, "invalid_input")
	request("POST", correction+"/prepare", prepare, 200, "2026-11-17")
	request("POST", correction+"/allow", fmt.Sprintf(`{"correctionMealId":"%d","noticeRevision":"planner-v1"}`, meals[2].ID), 409, "planner_permission")
	wait(request("POST", correction+"/allow", prepare[:len(prepare)-1]+`,"noticeRevision":"planner-v1"}`, 202, "admitted"))
	var stored int64
	if err := api.Store.DB.Model(&store.Meal{}).Where("meal_id=?", meals[1].ID).Count(&stored).Error; err != nil || stored != 0 {
		t.Fatalf("the reviewed correction did not replace its target: %d %v", stored, err)
	}
	if err := api.Store.DB.Model(&store.Meal{}).Where("meal_id=?", meals[2].ID).Count(&stored).Error; err != nil || stored != 1 {
		t.Fatalf("the correction changed an unapproved target: %d %v", stored, err)
	}
	request("POST", base+strings.Repeat("c", 32)+"/prepare", object, 409, "planning_limit")
}
