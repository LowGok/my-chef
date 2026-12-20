package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/LowGok/my-chef/internal/config"
)

func TestPublicReviewerUnixIngressStaysClosedWithoutActivatedRuntime(t *testing.T) {
	cfg := config.PublicReviewerIngress{Unix: &config.PublicReviewerUnixIngress{}}
	closeListener, err := startPublicReviewerIngress(context.Background(), nil, cfg, nil)
	if err == nil || closeListener != nil {
		t.Fatal("explicit Unix mode should refuse startup until its runtime is available")
	}
}

func TestPublicReviewerUnixIngressNeedsProcessBoundActivation(t *testing.T) {
	t.Setenv("LISTEN_PID", "0")
	t.Setenv("LISTEN_FDS", "2")
	t.Setenv("LISTEN_FDNAMES", "reviewer:reviewer-control")
	cfg := config.PublicReviewerIngress{Unix: &config.PublicReviewerUnixIngress{
		Socket: "/run/mychef-reviewer/reviewer.sock",
	}, ControlSocket: "/run/mychef-reviewer/control.sock"}
	closeListener, err := startPublicReviewerIngress(t.Context(), nil, cfg, nil)
	if err == nil || err.Error() != "invalid reviewer socket activation" || closeListener != nil {
		t.Fatalf("want rejection before descriptor adoption, got %v", err)
	}
}

func TestPublicReviewerLocalOperatorCannotSelectOrdinaryPolicy(t *testing.T) {
	handler := publicReviewerLocalOperator(nil)
	for _, target := range []string{"/ordinary-policy", "/policy?unexpected=1", "/nested/../policy", "/policy/"} {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
			if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("local operator admitted %s %s", method, target)
			}
		}
	}
}
