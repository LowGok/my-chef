package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type reviewerRoundTripFunc func(*http.Request) (*http.Response, error)

func (f reviewerRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPublicReviewerRelayRejectsBeforeUncertainReplay(t *testing.T) {
	calls := 0
	relay := PublicReviewerRelay(reviewerRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.GetBody != nil || r.Header.Get("Idempotency-Key") != "" || r.Header.Get(publicReviewerClientIPHeader) != "192.0.2.21" {
			t.Error("relay forwarded caller identity or enabled mutation replay")
		}
		return nil, io.ErrUnexpectedEOF
	}))
	call := func(host, path string, source []string, result int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader("{}"))
		req.Host = host
		req.Header["Cf-Connecting-Ip"] = source
		req.Header.Set("Idempotency-Key", "fixture")
		rec := httptest.NewRecorder()
		relay.ServeHTTP(rec, req)
		if rec.Code != result || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("got %d, want %d with no-store", rec.Code, result)
		}
	}
	const shopping = "/api/native/app/v1/shopping/2026-12-07"
	call("elsewhere.test", shopping, []string{"192.0.2.21"}, http.StatusNotFound)
	call(reviewerHost, shopping, []string{"192.0.2.21", "192.0.2.22"}, http.StatusNotFound)
	call(reviewerHost, "/api/native/app/v1/shopping/%32"+"026-12-07", []string{"192.0.2.21"}, http.StatusNotFound)
	call(reviewerHost, shopping, []string{"192.0.2.21"}, http.StatusServiceUnavailable)
	if calls != 1 {
		t.Fatalf("forwarded %d times, want one", calls)
	}
}

func TestPublicReviewerRelayRejectsUnsafeUpstreamResponse(t *testing.T) {
	for _, test := range []struct {
		name, cookie string
		status       int
	}{
		{"redirect", "", http.StatusTemporaryRedirect},
		{"unrelated cookie", "unrelated=secret; Path=/; Secure; HttpOnly; SameSite=Strict", http.StatusOK},
		{"cookie domain", publicReviewerCookie + "=secret; Domain=mychef.dev; Path=/; Secure; HttpOnly; SameSite=Strict", http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			relay := PublicReviewerRelay(reviewerRoundTripFunc(func(*http.Request) (*http.Response, error) {
				res := &http.Response{StatusCode: test.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("hidden"))}
				if test.cookie != "" {
					res.Header.Set("Set-Cookie", test.cookie)
				}
				res.Header.Set("Location", "https://other.invalid/")
				return res, nil
			}))
			req := httptest.NewRequest(http.MethodPost, publicReviewerBrowserChallenge, nil)
			req.Host = reviewerHost
			req.Header.Set("Origin", publicReviewerOrigin)
			req.Header.Set("Cf-Connecting-Ip", "192.0.2.21")
			rec := httptest.NewRecorder()
			relay.ServeHTTP(rec, req)
			if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Location") != "" ||
				rec.Header().Get("Set-Cookie") != "" || strings.Contains(rec.Body.String(), "hidden") {
				t.Fatal("unsafe upstream response reached caller")
			}
		})
	}
}

func TestPublicReviewerRelayCancellationReachesBackend(t *testing.T) {
	entered := make(chan struct{})
	done := make(chan struct{})
	relay := PublicReviewerRelay(reviewerRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > 30*time.Second {
			t.Error("backend request has no bounded deadline")
		}
		close(entered)
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(time.Second):
			t.Error("cancellation did not reach backend")
			return nil, context.DeadlineExceeded
		}
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/native/app/v1/shopping/2026-12-07", strings.NewReader("{}"))
	req.Host = reviewerHost
	req.Header.Set("Cf-Connecting-Ip", "192.0.2.21")
	rec := httptest.NewRecorder()
	go func() {
		relay.ServeHTTP(rec, req)
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("backend never admitted the test request")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not retire the request")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatal("canceled backend returned success")
	}
}
