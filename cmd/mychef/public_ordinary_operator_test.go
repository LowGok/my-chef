package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	httpapi "github.com/LowGok/my-chef/internal/http"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicOrdinaryOperatorRequiresCurrentProcessAndRevision(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "ordinary.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	api := httpapi.New(s, nil, httpapi.Config{}, nil)
	public, control, err := api.PublicReviewerEntry(t.Context(), "fixture", "fixture-audience", "fixture-service.access", 1, strings.Repeat("a", 32))
	if err != nil {
		t.Fatal(err)
	}
	operator := publicReviewerOperator(control)
	request := func(h http.Handler, method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != status {
			t.Fatalf("%s %s returned %d, want %d", method, path, w.Code, status)
		}
		return w
	}
	const path = "/ordinary-policy"
	request(public, http.MethodGet, path, "", http.StatusNotFound)
	request(public, http.MethodPut, path, "{}", http.StatusNotFound)
	var state httpapi.PublicOrdinaryStatus
	if reply := request(operator, http.MethodGet, path, "", http.StatusOK); json.Unmarshal(reply.Body.Bytes(), &state) != nil ||
		state.Active || state.Revision != 0 || state.Instance == "" {
		t.Fatal("ordinary operator did not start closed")
	}
	update := func(permit httpapi.PublicOrdinaryPermit, status int) {
		t.Helper()
		raw, err := json.Marshal(permit)
		if err != nil {
			t.Fatal(err)
		}
		request(operator, http.MethodPut, path, string(raw), status)
	}
	request(operator, http.MethodPut, path, `{"instance":"fixture","expectedRevision":0}`, http.StatusBadRequest)
	update(httpapi.PublicOrdinaryPermit{Instance: "wrong-process", ExpectedRevision: 0, Active: true}, http.StatusConflict)
	permit := httpapi.PublicOrdinaryPermit{Instance: state.Instance, ExpectedRevision: 0, Active: true}
	update(permit, http.StatusOK)
	update(permit, http.StatusConflict)
	permit.ExpectedRevision, permit.Active = 1, false
	update(permit, http.StatusOK)
	if result, err := control.OrdinaryStatus(t.Context()); err != nil || result.Active || result.Revision != 2 {
		t.Fatal("ordinary withdrawal did not commit the next closed revision")
	}
}
