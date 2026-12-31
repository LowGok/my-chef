package httpapi

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicOrdinaryIngressKeepsEnrollmentAndRecoveryBehindOpenPolicy(t *testing.T) {
	a, _ := testAPI(t)
	edge, assertion := publicReviewerEdgeFixture(t)
	jwt := assertion(nil)
	control := newPublicReviewerControl(a.Store, publicReviewerAccount{})
	reviewers := &control.sessions
	entry := a.publicReviewerEntry(reviewers, edge)
	request := func(method, path, body string, trusted bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = "mychef.dev"
		req.TLS = &tls.ConnectionState{}
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "/api/v1/") {
			req.Header.Set("Origin", publicReviewerOrigin)
		}
		req.Header.Set(publicReviewerClientIPHeader, "192.0.2.12")
		if trusted {
			req.Header.Set("Cf-Access-Jwt-Assertion", jwt)
		}
		response := httptest.NewRecorder()
		entry.ServeHTTP(response, req)
		return response
	}
	checkClosed := func(label string) {
		t.Helper()
		for _, route := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/api/v1/session", ""},
			{http.MethodPost, "/api/v1/register", "{}"},
			{http.MethodPost, "/api/v1/login", "{}"},
			{http.MethodPost, requestRecoveryPath, "{}"},
			{http.MethodPost, completeRecoveryPath, "{}"},
			{http.MethodPost, nativeAppPrefix + "session", `{"platform":"android"}`},
			{http.MethodPost, nativeAppPrefix + "login", "{}"},
			{http.MethodPost, nativeAppPrefix + "refresh", "{}"},
		} {
			response := request(route.method, route.path, route.body, true)
			if response.Code != http.StatusNotFound || len(response.Result().Cookies()) != 0 {
				t.Errorf("%s %s %s gave status %d or issued a cookie", label, route.method, route.path, response.Code)
			}
		}
	}

	policyStatus := func() (bool, string) {
		t.Helper()
		response := request(http.MethodGet, publicReviewerPolicyPath, "", true)
		var status struct {
			Active bool   `json:"active"`
			Mode   string `json:"mode"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &status) != nil {
			t.Fatalf("authenticated public status route returned %d", response.Code)
		}
		return status.Active, status.Mode
	}
	if active, mode := policyStatus(); active || mode != "closed" {
		t.Fatal("initial status must be closed")
	}
	checkClosed("initially closed")
	now := time.Now()
	if !reviewers.open(publicReviewerPolicy{revision: 1, closesAt: now.Add(time.Minute)},
		publicReviewerAccount{id: 1, incarnation: strings.Repeat("a", 32)}) {
		t.Fatal("could not open the disposable reviewer permit")
	}
	if active, mode := policyStatus(); active || mode != "reviewer" {
		t.Fatal("reviewer status must keep the ordinary policy closed")
	}
	checkClosed("reviewer permit only")
	reviewers.close()

	if _, err := a.Store.SetPublicNativeIdentityPolicy(t.Context(), 0, true, 0, now); err != nil {
		t.Fatal(err)
	}
	if response := request(http.MethodPost, nativeAppPrefix+"session", `{"platform":"android"}`, false); response.Code != http.StatusNotFound {
		t.Errorf("unverified edge could start native session: %d", response.Code)
	}
	t.Run("authorized policy exposes public availability", func(t *testing.T) {
		if active, _ := policyStatus(); !active {
			t.Error("authorized ordinary policy did not activate public status")
		}
	})
	t.Run("native bootstrap creates a public family", func(t *testing.T) {
		response := request(http.MethodPost, nativeAppPrefix+"session", `{"platform":"android"}`, true)
		var payload struct {
			Native auth.NativeTokens `json:"native"`
		}
		if response.Code != http.StatusCreated || json.Unmarshal(response.Body.Bytes(), &payload) != nil ||
			payload.Native.AccessToken == "" || payload.Native.RefreshToken == "" {
			t.Fatalf("authorized ordinary native bootstrap returned %d or missing credentials", response.Code)
		}
		ctx := auth.WithNativeIdentity(t.Context(), store.PublicNativeLane)
		public, err := a.Auth.NativeLoad(auth.WithNativeIdentityPolicy(ctx, 1, 0), payload.Native.AccessToken)
		if err != nil || public.IdentityLane != store.PublicNativeLane || public.IdentityRevision != 1 || public.Session.UserID != nil {
			t.Fatal("native bootstrap did not create an anonymous family bound to the exact public policy")
		}
		for _, lane := range []string{"preview", "app"} {
			if _, err := a.Auth.NativeLoad(auth.WithNativeIdentity(t.Context(), lane), payload.Native.AccessToken); err == nil {
				t.Errorf("the %s lane accepted a public bootstrap credential", lane)
			}
		}
	})
	t.Run("browser bootstrap", func(t *testing.T) {
		if response := request(http.MethodGet, "/api/v1/session", "", true); response.Code != http.StatusOK {
			t.Errorf("authorized ordinary browser bootstrap returned %d", response.Code)
		}
	})
	t.Run("shared address keeps its customer watches and a separate ceiling", func(t *testing.T) {
		// Exhaust one minute's quota deterministically. Stale revisions return
		// immediately but consume the same request budget as a three-second watch.
		// Four simultaneous customers each need twenty renewals per minute.
		const customers = 4
		results := make(chan int, customers*20)
		load := func() int {
			req := httptest.NewRequest(http.MethodGet, publicReviewerPolicyPath, nil)
			req.Host = "mychef.dev"
			req.TLS = &tls.ConnectionState{}
			req.Header.Set(publicReviewerClientIPHeader, "192.0.2.55")
			req.Header.Set("Cf-Access-Jwt-Assertion", jwt)
			req.Header.Set("Accept", "application/json; watch=2")
			response := httptest.NewRecorder()
			entry.ServeHTTP(response, req)
			return response.Code
		}
		for range customers {
			go func() {
				for range 20 {
					results <- load()
				}
			}()
		}
		for range customers * 20 {
			if code := <-results; code != http.StatusOK {
				t.Errorf("shared customer watch failed with %d", code)
			}
		}
		for i := customers * 20; i < 180; i++ {
			if code := load(); code != http.StatusOK {
				t.Fatalf("watch %d returned %d", i+1, code)
			}
		}
		if code := load(); code != http.StatusTooManyRequests {
			t.Fatalf("watch ceiling missing: %d", code)
		}
		if active, _ := policyStatus(); !active {
			t.Fatal("watch quota consumed the immediate policy probe")
		}
	})

	// A foreground client with no account traffic must see the withdrawal
	// before the ordinary long-poll timeout, even if a fresh probe stalls.
	req := httptest.NewRequest(http.MethodGet, publicReviewerPolicyPath, nil)
	req.Host = "mychef.dev"
	req.TLS = &tls.ConnectionState{}
	req.Header.Set(publicReviewerClientIPHeader, "192.0.2.12")
	req.Header.Set("Cf-Access-Jwt-Assertion", jwt)
	req.Header.Set("Accept", "application/json; watch=1")
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		entry.ServeHTTP(response, req)
		done <- response
	}()
	select {
	case <-done:
		t.Fatal("foreground request returned before withdrawal")
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := control.ChangeOrdinary(t.Context(), PublicOrdinaryPermit{Instance: control.instance, ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	select {
	case response := <-done:
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"mode":"closed"`) {
			t.Fatalf("expected a closed decision, got %d", response.Code)
		}
	case <-time.After(time.Second):
		t.Fatal("foreground request missed withdrawal")
	}
	if active, mode := policyStatus(); active || mode != "closed" {
		t.Fatal("withdrawal must return status to closed")
	}
	checkClosed("withdrawn without grace")
}
