package httpapi

import (
	"context"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/store"
)

const publicBrowserSessionCookie = "__Host-mychef_public_session"

var publicPlannerRequestPath = regexp.MustCompile(`^/(?:api/v1|api/native/app/v1)/planner-permissions/[a-f0-9]{32}(/(?:prepare|allow))?$`)

func publicOrdinaryRoute(r *http.Request) bool {
	if route, ok := matchPublicReviewerCore(r); ok && (route.path == "menus" || route.path == "shopping") {
		return true
	}
	path := r.URL.EscapedPath()
	if match := publicPlannerRequestPath.FindStringSubmatch(path); len(match) != 0 && r.URL.RawQuery == "" {
		if match[1] != "" {
			return r.Method == http.MethodPost
		}
		return r.Method == http.MethodGet || r.Method == http.MethodDelete
	}
	if r.Method == http.MethodGet && r.URL.RawQuery == "" && publicOrdinaryMealDetail(path) {
		return true
	}
	if suffix, native := strings.CutPrefix(path, nativeAppPrefix); native {
		if isAppleReminderExchange(suffix) {
			return r.Method == http.MethodPost && r.URL.RawQuery == ""
		}
		switch suffix {
		case "session":
			return r.Method == http.MethodGet || r.Method == http.MethodPost
		case "email/verification/resend", "email/verification/confirm":
			return r.Method == http.MethodPost && !r.URL.ForceQuery && r.URL.RawQuery == ""
		case "login", "refresh", "logout", "account/deletion":
			return r.Method == http.MethodPost
		case "profile", "planning-reminders":
			return r.Method == http.MethodGet || r.Method == http.MethodPut
		case "planning-reminders/installation":
			return r.Method == http.MethodPut || r.Method == http.MethodDelete
		case publicAppleContextSuffix, publicAppleChallengeSuffix, publicAppleEnrollSuffix, publicApplePrepareSuffix, publicAppleLaunchSuffix, publicAppleRefusalChallengeSuffix, publicAppleRefusalSuffix:
			return r.Method == http.MethodPost && !r.URL.ForceQuery && r.URL.RawQuery == ""
		case publicAppleOffersSuffix, publicPlayOffersSuffix:
			return r.Method == http.MethodGet && r.URL.RawQuery == "" && !r.URL.ForceQuery
		case publicPlayPrepareSuffix, publicPlayContextSuffix, publicPlayChallengeSuffix, publicPlayEnrollSuffix, publicPlayConfirmSuffix, publicPlayLaunchSuffix, publicPlayRefusalChallengeSuffix, publicPlayRefusalSuffix, "planning-reminders/open":
			return r.Method == http.MethodPost
		default:
			return false
		}
	}
	switch path {
	case "/api/v1/session":
		return r.Method == http.MethodGet
	case "/api/v1/profile":
		return r.Method == http.MethodGet || r.Method == http.MethodPut
	case "/api/v1/login", "/api/v1/logout", "/api/v1/register", "/api/v1/signup/inspect",
		"/api/v1/signup/complete", "/api/v1/account/deletion", requestRecoveryPath, completeRecoveryPath:
		return r.Method == http.MethodPost
	default:
		return false
	}
}

func publicOrdinaryMealDetail(path string) bool {
	suffix, native := strings.CutPrefix(path, nativeAppPrefix)
	if !native {
		var browser bool
		suffix, browser = strings.CutPrefix(path, "/api/v1/")
		if !browser {
			return false
		}
	}
	kind, rawID, ok := strings.Cut(suffix, "/")
	if !ok || (kind != "menus" && kind != "recipes") {
		return false
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == rawID
}

func (a *API) registerPublicCore(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/menus", a.publicCore(a.history))
	mux.HandleFunc("GET /api/v1/menus/{id}", a.publicCore(a.menu))
	mux.HandleFunc("GET /api/v1/recipes/{id}", a.publicCore(a.recipe))
	// Shopping reads can persist server-derived changes as well as writes.
	mux.HandleFunc("GET /api/v1/shopping/{week}", a.publicCore(a.shopping))
	mux.HandleFunc("PUT /api/v1/shopping/{week}", a.publicCore(a.saveShopping))
}

func (a *API) publicCore(next http.HandlerFunc) http.HandlerFunc {
	verified := a.guardVerified(func(w http.ResponseWriter, r *http.Request) {
		owner := strconv.FormatInt(*info(r).Session.UserID, 10)
		if a.throttle(w, r, "core-account:"+r.Method+":"+owner, 60) {
			next(w, r)
		}
	})
	return func(w http.ResponseWriter, r *http.Request) {
		// The ordinary dispatcher already replaced the address with the verified edge client.
		if a.throttle(w, r, "core-client:"+r.Method+":"+address(r), 60) {
			verified(w, r)
		}
	}
}

// These routes share the authenticated app ingress with reviewer access. An
// ordinary policy grants no access while a reviewer permit owns the listener.
func (a *API) publicOrdinaryRoutes(reviewers *publicReviewerSessions, access *publicReviewerAccess) func(http.ResponseWriter, *http.Request) bool {
	browser := http.NewServeMux()
	browser.HandleFunc("GET /api/v1/session", a.session)
	browser.HandleFunc("POST /api/v1/login", a.guard(false, a.login))
	browser.HandleFunc("POST /api/v1/logout", a.guard(true, a.logout))
	browser.HandleFunc("GET /api/v1/profile", a.guardVerified(a.profile))
	browser.HandleFunc("PUT /api/v1/profile", a.guardVerified(a.updateProfile))
	if a.Config.Lifecycle != nil {
		browser.HandleFunc("POST /api/v1/account/deletion", a.guard(true, a.deleteAccount))
	}
	if a.Config.SignUp != nil {
		browser.HandleFunc("POST /api/v1/register", a.guard(false, a.signUpRequest))
		browser.HandleFunc("POST /api/v1/signup/inspect", a.guard(false, a.signUpInspect))
		browser.HandleFunc("POST /api/v1/signup/complete", a.guard(false, a.signUpComplete))
	}
	if a.Config.Recovery != nil {
		browser.HandleFunc("POST "+requestRecoveryPath, a.recoveryRoute(true, a.requestRecovery))
		browser.HandleFunc("POST "+completeRecoveryPath, a.recoveryRoute(false, a.completeRecovery))
	}
	browser.HandleFunc("/api/", http.NotFound)
	native := http.NewServeMux()
	native.HandleFunc("GET /api/v1/session", a.session)
	native.HandleFunc("POST /api/v1/session", a.nativeStart)
	native.HandleFunc("POST /api/v1/login", a.guard(false, a.login))
	native.HandleFunc("POST /api/v1/refresh", a.nativeRefresh)
	native.HandleFunc("POST /api/v1/logout", a.guard(true, a.logout))
	if a.Config.Verification != nil {
		native.HandleFunc("POST /api/v1/email/verification/resend", a.restrictedMobileAccount(a.resendEmailVerification))
		native.HandleFunc("POST /api/v1/email/verification/confirm", a.restrictedMobileAccount(a.confirmEmailVerification))
	}
	for _, operation := range []string{publicAppleContextSuffix, publicAppleChallengeSuffix, publicAppleEnrollSuffix, publicApplePrepareSuffix, publicAppleLaunchSuffix, publicAppleRefusalChallengeSuffix, publicAppleRefusalSuffix} {
		native.HandleFunc("POST "+nativeDispatchPrefix+operation, a.publicAppleOperation(operation))
	}
	native.HandleFunc("GET "+nativeDispatchPrefix+publicAppleOffersSuffix, a.publicAppleOperation(publicAppleOffersSuffix))
	native.HandleFunc("GET "+nativeDispatchPrefix+publicPlayOffersSuffix, a.readPublicPlayOffers)
	native.HandleFunc("POST "+nativeDispatchPrefix+publicPlayPrepareSuffix, a.preparePublicPlayCheckout)
	for _, operation := range []string{publicPlayContextSuffix, publicPlayChallengeSuffix, publicPlayEnrollSuffix, publicPlayConfirmSuffix} {
		native.HandleFunc("POST "+nativeDispatchPrefix+operation, a.publicPlayInstallation(operation))
	}
	for _, operation := range []string{publicPlayLaunchSuffix, publicPlayRefusalChallengeSuffix, publicPlayRefusalSuffix} {
		native.HandleFunc("POST "+nativeDispatchPrefix+operation, a.publicPlayOperation(operation))
	}
	native.HandleFunc("GET /api/v1/profile", a.guardVerified(a.profile))
	native.HandleFunc("PUT /api/v1/profile", a.guardVerified(a.updateProfile))
	if a.Config.Lifecycle != nil {
		native.HandleFunc("POST /api/v1/account/deletion", a.guard(true, a.deleteAccount))
	}
	a.registerPublicCore(browser)
	a.registerPublicCore(native)
	a.reminderRoutes(native)
	a.plannerRoutes(browser)
	a.plannerRoutes(native)
	dispatchBrowser := a.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := info(r)
		caller.PublicBrowser = true
		browser.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), contextKey{}, caller)))
	}))
	dispatchNative := a.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		native.ServeHTTP(w, nativeRequest(r, nativeDispatchPrefix, store.PublicNativeLane))
	}))
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !publicOrdinaryRoute(r) || a.Store == nil {
			return false
		}
		client := access.clientAddress(r)
		if !client.IsValid() {
			http.NotFound(w, r)
			return true
		}
		a.Store.PublicNativeIdentityWork.RLock()
		reviewers.mu.RLock()
		release := sync.OnceFunc(func() {
			reviewers.mu.RUnlock()
			a.Store.PublicNativeIdentityWork.RUnlock()
		})
		defer release()
		if reviewers.policy.active(time.Now()) {
			return false
		}
		policy, err := a.Store.PublicNativeIdentityPolicy(r.Context())
		if err != nil {
			http.Error(w, "App temporarily unavailable", http.StatusServiceUnavailable)
			return true
		}
		if !policy.Active {
			return false
		}
		path := r.URL.EscapedPath()
		suffix, isNative := strings.CutPrefix(path, nativeAppPrefix)
		if r.URL.RawQuery != "" && suffix != "menus" && path != "/api/v1/menus" {
			http.NotFound(w, r)
			return true
		}
		ctx := store.WithPublicNativeIdentityAuthority(r.Context(), policy.Revision, 0)
		if isNative {
			ctx = auth.WithNativeIdentityPolicy(ctx, policy.Revision, 0)
		} else {
			if len(r.Header.Values("Authorization")) != 0 || len(r.CookiesNamed(publicBrowserSessionCookie)) > 1 {
				http.NotFound(w, r)
				return true
			}
			ctx = auth.WithPublicBrowserPolicy(ctx, policy.Revision)
		}
		next := r.Clone(ctx)
		if isNative {
			next.URL.Path, next.URL.RawPath = nativeDispatchPrefix+suffix, ""
		}
		next.RemoteAddr = net.JoinHostPort(client.String(), "0")
		for _, header := range []string{
			"X-Forwarded-For", publicReviewerClientIPHeader, "Cf-Access-Jwt-Assertion",
			"Cf-Access-Client-Id", "Cf-Access-Client-Secret",
		} {
			next.Header.Del(header)
		}
		if isNative {
			// Play Integrity holds a separate cancellable policy admission at
			// submission and uses a live app writer at the final commit.
			if suffix == publicPlayLaunchSuffix {
				release()
				next = next.WithContext(context.WithValue(next.Context(), publicPlayOwnsAccountFenceKey{}, true))
			}
			dispatchNative.ServeHTTP(w, next)
		} else {
			dispatchBrowser.ServeHTTP(w, next)
		}
		return true
	}
}

func (a *API) restrictedMobileAccount(next http.HandlerFunc) http.HandlerFunc {
	return a.guard(true, func(w http.ResponseWriter, r *http.Request) {
		current := info(r)
		user, err := a.liveSessionUser(r.Context(), *current.Session.UserID, current.Token)
		if err != nil {
			a.err(w, r, err)
			return
		}
		if user.EmailVerifiedAt != nil {
			a.fail(w, r, http.StatusForbidden, "verification_not_required", "This account already has a verified address.")
			return
		}
		next(w, r)
	})
}
