package billing

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestAndroidAttestationCacheRetainsOnlyCurrentTrustedStatus(t *testing.T) {
	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	published := now
	body := `{"entries":{"12":{"status":"REVOKED"}}}`
	status := http.StatusOK
	calls := 0
	client := &http.Client{Transport: playTestTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.String() != androidAttestationStatusURL || req.Method != http.MethodGet ||
			req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Fatal("attestation refresh carried private request state")
		}
		resp := playTestReply(status, body)
		resp.Header.Set("Date", published.Format(http.TimeFormat))
		resp.Header.Set("Cache-Control", "public, max-age=120")
		return resp, nil
	})}
	cache := &AndroidAttestationCache{client: client, clock: func() time.Time { return now }}
	if cache.Current() != nil || calls != 0 {
		t.Fatal("status reader started a provider request")
	}
	cache.refresh(t.Context())
	if !errors.Is(cache.Current().check([]string{"12"}, now), ErrPurchaseBinding) {
		t.Fatal("the current revocation was unavailable")
	}
	now = now.Add(time.Minute)
	published = published.Add(-time.Second)
	body = `{"entries":{}}`
	cache.refresh(t.Context())
	if !errors.Is(cache.Current().check([]string{"12"}, now), ErrPurchaseBinding) {
		t.Fatal("an older provider response undid a current revocation")
	}
	status = http.StatusServiceUnavailable
	cache.refresh(t.Context())
	if !errors.Is(cache.Current().check([]string{"12"}, now), ErrPurchaseBinding) {
		t.Fatal("a temporary failure discarded current verified status")
	}
	now = now.Add(time.Minute)
	if cache.Current() != nil || calls != 3 {
		t.Fatal("expired status remained usable or a reader triggered network access")
	}
	status, published = http.StatusOK, now
	cache.refresh(t.Context())
	if cache.Current().check([]string{"12"}, now) != nil || calls != 4 {
		t.Fatal("a current replacement did not recover availability")
	}
}

func TestAndroidAttestationCacheDoesNotRefreshAfterStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cache := &AndroidAttestationCache{client: &http.Client{Transport: playTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("the stopped runtime attempted an attestation refresh")
		return nil, ErrStoreUnavailable
	})}, clock: time.Now}
	cache.Run(ctx)
	if cache.Current() != nil {
		t.Fatal("stopped runtime offered an attestation snapshot")
	}
}
