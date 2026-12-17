package httpapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/domain"
	"github.com/LowGok/my-chef/internal/store"
)

type publicReviewerRoute struct {
	browser bool
	path    string
	week    string
}

// Match only core reviewer operations. All other app paths remain closed.
func matchPublicReviewerCore(r *http.Request) (publicReviewerRoute, bool) {
	path := r.URL.EscapedPath()
	suffix, browser := strings.CutPrefix(path, "/api/v1/")
	if !browser {
		var found bool
		suffix, found = strings.CutPrefix(path, nativeAppPrefix)
		if !found {
			return publicReviewerRoute{}, false
		}
	}
	if suffix == "menus" && r.Method == http.MethodGet {
		return publicReviewerRoute{browser: browser, path: "menus"}, true
	}
	if !browser && suffix == "reviewer/profile" && r.Method == http.MethodGet && r.URL.RawQuery == "" {
		return publicReviewerRoute{path: "profile"}, true
	}
	week, shopping := strings.CutPrefix(suffix, "shopping/")
	if shopping && (r.Method == http.MethodGet || r.Method == http.MethodPut) && r.URL.RawQuery == "" {
		if _, err := time.Parse(time.DateOnly, week); err == nil {
			return publicReviewerRoute{browser: browser, path: "shopping", week: week}, true
		}
	}
	return publicReviewerRoute{}, false
}

func (a *API) publicReviewerCore(w http.ResponseWriter, r *http.Request, sessions *publicReviewerSessions, route publicReviewerRoute) {
	key, ok := reviewerSessionKey(r, route.browser)
	if !ok {
		http.Error(w, "Reviewer access unavailable", http.StatusForbidden)
		return
	}
	var input domain.ShoppingList
	if r.Method == http.MethodPut && !a.decode(w, r, &input) {
		return
	}
	data, owner, err := a.readOrSavePublicReviewerCore(r, sessions, key, route, input)
	if errors.Is(err, store.ErrAccountAccess) {
		http.Error(w, "Reviewer access unavailable", http.StatusForbidden)
		return
	}
	if err != nil {
		if route.path == "shopping" {
			a.shoppingError(w, r, err)
		} else {
			a.err(w, r, err)
		}
		return
	}
	w.Header().Set("X-MyChef-User", strconv.FormatInt(owner, 10))
	a.write(w, http.StatusOK, data)
}

// An acknowledged withdrawal may not race a write using an old reviewer permit.
// Hold the policy read lock through the bounded store call, then write the response
// after releasing it. The store verifies the incarnation in its own transaction.
func (a *API) readOrSavePublicReviewerCore(r *http.Request, sessions *publicReviewerSessions, key [sha256.Size]byte, route publicReviewerRoute, input domain.ShoppingList) (any, int64, error) {
	sessions.mu.RLock()
	defer sessions.mu.RUnlock()
	entry, ok := sessions.activeSession(key, route.browser, time.Now())
	if !ok {
		return nil, 0, store.ErrAccountAccess
	}
	account := sessions.account
	ctx, cancel := context.WithDeadline(r.Context(), entry.expiresAt)
	defer cancel()
	ctx = store.WithPublicReviewerIdentity(ctx, account.id, account.incarnation, account.email, entry.credential)
	if route.path == "profile" {
		data, err := a.Store.PublicReviewerProfile(ctx, account.id, account.incarnation, account.email, entry.credential)
		return data, account.id, err
	}
	if route.path == "menus" {
		query, err := reviewerMenuQuery(r.URL.RawQuery)
		if err != nil {
			return nil, account.id, err
		}
		data, err := a.Store.History(ctx, account.id, query.from, query.to, query.limit, query.offset)
		return data, account.id, err
	}
	if r.Method == http.MethodPut {
		data, err := a.Store.SaveShopping(ctx, account.id, route.week, input)
		return data, account.id, err
	}
	data, err := a.Store.Shopping(ctx, account.id, route.week)
	return data, account.id, err
}

func reviewerMenuQuery(raw string) (historyInput, error) {
	if len(raw) > 128 || strings.ContainsAny(raw, "%+") {
		return historyInput{}, auth.ErrInput
	}
	query, err := url.ParseQuery(raw)
	if err != nil {
		return historyInput{}, auth.ErrInput
	}
	for key, values := range query {
		if len(values) != 1 || (key != "from" && key != "to" && key != "limit" && key != "offset") {
			return historyInput{}, auth.ErrInput
		}
	}
	return parseHistoryInput(query)
}
