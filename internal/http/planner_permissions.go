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

type plannerIntent struct {
	Input         domain.MenuInput `json:"input"`
	IncludeImages bool             `json:"includeImages"`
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
	if intent.Input.Validate() != nil {
		a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the menu dates and preferences.")
		return
	}
	if !a.throttle(w, r, "planner-prepare:"+strconv.FormatInt(key.Owner, 10), 10) {
		return
	}
	reply, err := service.PreparePlanner(r.Context(), key, personalActor(r), intent.Input, intent.IncludeImages)
	a.plannerReply(w, r, http.StatusOK, reply, err)
}

func (a *API) allowPlanner(w http.ResponseWriter, r *http.Request, service plannerPermissionService, key store.PlannerPermissionKey) {
	var intent plannerAllow
	if !a.decode(w, r, &intent) {
		return
	}
	if intent.Input.Validate() != nil || len(intent.NoticeRevision) < 1 || len(intent.NoticeRevision) > 100 {
		a.fail(w, r, http.StatusBadRequest, "invalid_input", "Check the plan and the permission notice.")
		return
	}
	if !a.throttle(w, r, "generate:"+strconv.FormatInt(key.Owner, 10), 5) {
		return
	}
	reply, err := service.AllowPlanner(r.Context(), key, personalActor(r), intent.Input, intent.IncludeImages, intent.NoticeRevision)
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
