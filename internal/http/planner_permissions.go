package httpapi

import (
	"context"
	"net/http"
	"strconv"

	"github.com/LowGok/my-chef/internal/domain"
	"github.com/LowGok/my-chef/internal/store"
)

type plannerPermissionService interface {
	PreparePlanner(context.Context, store.PlannerPermissionKey, store.PersonalActor, domain.MenuInput, bool) (domain.PlannerNotice, error)
	AllowPlanner(context.Context, store.PlannerPermissionKey, store.PersonalActor, domain.MenuInput, bool, string) (domain.PlannerRequestStatus, error)
	PlannerStatus(context.Context, store.PlannerPermissionKey) (domain.PlannerRequestStatus, error)
	CancelPlanner(context.Context, store.PlannerPermissionKey) (domain.PlannerRequestStatus, error)
}

type plannerCorrectionService interface {
	PreparePlannerCorrection(context.Context, store.PlannerPermissionKey, store.PersonalActor, int64, bool) (domain.PlannerNotice, error)
	AllowPlannerCorrection(context.Context, store.PlannerPermissionKey, store.PersonalActor, int64, bool, string) (domain.PlannerRequestStatus, error)
}

type plannerIntent struct {
	Input            *domain.MenuInput `json:"input"`
	CorrectionMealID string            `json:"correctionMealId"`
	IncludeImages    bool              `json:"includeImages"`
}

func (intent plannerIntent) request() (input domain.MenuInput, correctionID int64, ok bool) {
	if intent.Input != nil {
		return *intent.Input, 0, intent.CorrectionMealID == "" && intent.Input.Validate() == nil
	}
	id, err := strconv.ParseInt(intent.CorrectionMealID, 10, 64)
	return input, id, err == nil && id > 0 && strconv.FormatInt(id, 10) == intent.CorrectionMealID
}

type plannerAllow struct {
	plannerIntent
	NoticeRevision string `json:"noticeRevision"`
}

func (a *API) plannerRoutes(mux *http.ServeMux) {
	const route = "/api/v1/planner-permissions/{handle}"
	mux.HandleFunc("POST "+route+"/prepare", a.plannerRoute(a.preparePlanner))
	mux.HandleFunc("POST "+route+"/allow", a.plannerRoute(a.allowPlanner))
	mux.HandleFunc("GET "+route, a.plannerRoute(a.plannerStatus))
	mux.HandleFunc("DELETE "+route, a.plannerRoute(a.cancelPlanner))
}

type plannerHandler func(http.ResponseWriter, *http.Request, plannerPermissionService, store.PlannerPermissionKey)

func (a *API) plannerRoute(handler plannerHandler) http.HandlerFunc {
	guard := a.guardVerified(func(w http.ResponseWriter, r *http.Request) {
		service, ok := a.Generator.(plannerPermissionService)
		if !ok {
			a.fail(w, r, http.StatusServiceUnavailable, "planner_unavailable", "Planner permission is temporarily unavailable.")
			return
		}
		current := info(r)
		owner := *current.Session.UserID
		user, err := a.liveSessionUser(r.Context(), owner, current.Token)
		if err != nil {
			a.err(w, r, err)
			return
		}
		profile, err := a.Store.AccountProfile(r.Context(), user)
		if err != nil {
			a.err(w, r, err)
			return
		}
		lane := "app"
		var publicRevision int64
		if current.Native {
			lane = current.NativeLane
		}
		if current.PublicBrowser || lane == store.PublicNativeLane {
			var authorized bool
			publicRevision, authorized = store.PublicNativeIdentityOpenRevision(r.Context())
			if !authorized || user.EmailVerifiedAt == nil || *user.EmailVerifiedAt <= 0 {
				a.fail(w, r, http.StatusForbidden, "planner_unavailable", "Planner permission is temporarily unavailable.")
				return
			}
			if !a.throttle(w, r, "planner-account:"+r.Method+":"+strconv.FormatInt(owner, 10), 60) {
				return
			}
			lane = store.PublicNativeLane
		}
		key := store.PlannerPermissionKey{Owner: owner, Incarnation: profile.AccountInstance, Lane: lane, PublicRevision: publicRevision, Handle: r.PathValue("handle")}
		handler(w, r, service, key)
	})
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller := info(r)
		if (caller.PublicBrowser || caller.NativeLane == store.PublicNativeLane) &&
			!a.throttle(w, r, "planner-client:"+r.Method+":"+address(r), 60) {
			return
		}
		guard(w, r)
	}
}

func (a *API) preparePlanner(w http.ResponseWriter, r *http.Request, service plannerPermissionService, key store.PlannerPermissionKey) {
	var intent plannerIntent
	if !a.decode(w, r, &intent) {
		return
	}
	input, correctionID, ok := intent.request()
	if !ok {
		a.fail(w, r, http.StatusBadRequest, "invalid_input", "Choose a meal correction or check the menu dates and preferences.")
		return
	}
	if !a.throttle(w, r, "planner-prepare:"+strconv.FormatInt(key.Owner, 10), 10) {
		return
	}
	if correctionID != 0 {
		corrections, ok := service.(plannerCorrectionService)
		if !ok {
			a.plannerReply(w, r, http.StatusConflict, nil, store.ErrPlannerPermission)
			return
		}
		reply, err := corrections.PreparePlannerCorrection(r.Context(), key, personalActor(r), correctionID, intent.IncludeImages)
		a.plannerReply(w, r, http.StatusOK, reply, err)
		return
	}
	reply, err := service.PreparePlanner(r.Context(), key, personalActor(r), input, intent.IncludeImages)
	a.plannerReply(w, r, http.StatusOK, reply, err)
}

func (a *API) allowPlanner(w http.ResponseWriter, r *http.Request, service plannerPermissionService, key store.PlannerPermissionKey) {
	var intent plannerAllow
	if !a.decode(w, r, &intent) {
		return
	}
	input, correctionID, ok := intent.request()
	if !ok || len(intent.NoticeRevision) < 1 || len(intent.NoticeRevision) > 100 {
		a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the plan and the permission notice.")
		return
	}
	if !a.throttle(w, r, "generate:"+strconv.FormatInt(key.Owner, 10), 5) {
		return
	}
	if correctionID != 0 {
		corrections, ok := service.(plannerCorrectionService)
		if !ok {
			a.plannerReply(w, r, http.StatusConflict, nil, store.ErrPlannerPermission)
			return
		}
		reply, err := corrections.AllowPlannerCorrection(r.Context(), key, personalActor(r), correctionID, intent.IncludeImages, intent.NoticeRevision)
		a.plannerReply(w, r, http.StatusAccepted, reply, err)
		return
	}
	reply, err := service.AllowPlanner(r.Context(), key, personalActor(r), input, intent.IncludeImages, intent.NoticeRevision)
	a.plannerReply(w, r, http.StatusAccepted, reply, err)
}

func (a *API) plannerStatus(w http.ResponseWriter, r *http.Request, service plannerPermissionService, key store.PlannerPermissionKey) {
	reply, err := service.PlannerStatus(r.Context(), key)
	a.plannerReply(w, r, http.StatusOK, reply, err)
}

func (a *API) cancelPlanner(w http.ResponseWriter, r *http.Request, service plannerPermissionService, key store.PlannerPermissionKey) {
	reply, err := service.CancelPlanner(r.Context(), key)
	a.plannerReply(w, r, http.StatusOK, reply, err)
}

func (a *API) plannerReply(w http.ResponseWriter, r *http.Request, status int, reply any, err error) {
	if err != nil {
		a.generationError(w, r, err)
		return
	}
	a.write(w, status, reply)
}
