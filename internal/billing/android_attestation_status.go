package billing

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const androidAttestationStatusURL = "https://android.googleapis.com/attestation/status"

var androidAttestationSerial = regexp.MustCompile(`^[a-f1-9][a-f0-9]{0,39}$`)

// AndroidAttestationStatus is a point-in-time read from Google's public list.
// Both revoked and suspended certificates are refused.
type AndroidAttestationStatus struct {
	published, observed, until time.Time
	serials                    map[string]bool
}

// FetchAndroidAttestationStatus reads no app or installation data. The caller
// can share one immutable snapshot until its publisher-declared lifetime ends.
func FetchAndroidAttestationStatus(ctx context.Context, client *http.Client, clock func() time.Time) (*AndroidAttestationStatus, error) {
	if clock == nil {
		clock = time.Now
	}
	transport := http.DefaultTransport
	if client != nil && client.Transport != nil {
		transport = client.Transport
	}
	httpClient := &http.Client{Transport: transport, Timeout: 4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, androidAttestationStatusURL, nil)
	if err != nil {
		return nil, ErrStoreUnavailable
	}
	req.Header.Set("Accept", "application/json")
	resp, err := submitProviderRequest(httpClient, req)
	if err != nil {
		return nil, ErrStoreUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, ErrStoreUnavailable
	}
	const limit = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	at := clock()
	if err != nil || len(data) > limit {
		return nil, ErrStoreUnavailable
	}
	published, until, ok := androidStatusExpiry(resp.Header, at)
	if !ok {
		return nil, ErrStoreUnavailable
	}
	var result struct {
		Entries map[string]struct {
			Status string `json:"status"`
		} `json:"entries"`
	}
	if json.Unmarshal(data, &result) != nil || result.Entries == nil {
		return nil, ErrStoreUnavailable
	}
	blocked := make(map[string]bool, len(result.Entries))
	for id, entry := range result.Entries {
		if !androidAttestationSerial.MatchString(id) || entry.Status != "REVOKED" && entry.Status != "SUSPENDED" {
			return nil, ErrStoreUnavailable
		}
		blocked[id] = true
	}
	return &AndroidAttestationStatus{published: published, observed: at, until: until, serials: blocked}, nil
}

func androidStatusExpiry(headers http.Header, at time.Time) (time.Time, time.Time, bool) {
	const maximumSeconds = 86400
	if at.IsZero() || len(headers.Values("Date")) != 1 {
		return time.Time{}, time.Time{}, false
	}
	date, err := http.ParseTime(headers.Get("Date"))
	if err != nil || date.After(at.Add(30*time.Second)) {
		return time.Time{}, time.Time{}, false
	}
	var maxAge uint64
	for _, line := range headers.Values("Cache-Control") {
		for directive := range strings.SplitSeq(line, ",") {
			name, value, found := strings.Cut(strings.TrimSpace(directive), "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "no-store", "no-cache":
				return time.Time{}, time.Time{}, false
			case "max-age":
				seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 32)
				if !found || maxAge != 0 || err != nil || seconds == 0 || seconds > maximumSeconds {
					return time.Time{}, time.Time{}, false
				}
				maxAge = seconds
			}
		}
	}
	age := max(time.Duration(0), at.Sub(date))
	switch ages := headers.Values("Age"); len(ages) {
	case 0:
	case 1:
		seconds, err := strconv.ParseUint(ages[0], 10, 32)
		if err != nil || seconds > maximumSeconds {
			return time.Time{}, time.Time{}, false
		}
		age = max(age, time.Duration(seconds)*time.Second)
	default:
		return time.Time{}, time.Time{}, false
	}
	left := time.Duration(maxAge)*time.Second - age
	return date, at.Add(left), left > 0
}

// AndroidAttestationCache is owned by one runtime worker. Checkout requests
// read immutable snapshots from memory and never wait for the public feed.
type AndroidAttestationCache struct {
	client   *http.Client
	clock    func() time.Time
	snapshot atomic.Pointer[AndroidAttestationStatus]
}

func NewAndroidAttestationCache() *AndroidAttestationCache {
	return &AndroidAttestationCache{clock: time.Now}
}

func (c *AndroidAttestationCache) Current() *AndroidAttestationStatus {
	status := c.snapshot.Load()
	if status.check(nil, c.clock()) != nil {
		return nil
	}
	return status
}

// Run refreshes until the serving runtime stops. A transient provider failure
// keeps the last authenticated list usable only until its original expiry.
func (c *AndroidAttestationCache) Run(ctx context.Context) {
	defer c.snapshot.Store(nil)
	for ctx.Err() == nil {
		delay := c.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (c *AndroidAttestationCache) refresh(ctx context.Context) time.Duration {
	const retry = 30 * time.Second
	next, err := FetchAndroidAttestationStatus(ctx, c.client, c.clock)
	if err != nil || ctx.Err() != nil {
		return retry
	}
	if current := c.snapshot.Load(); current != nil && next.published.Before(current.published) {
		return retry
	}
	c.snapshot.Store(next)
	return max(retry, next.until.Sub(c.clock())-time.Minute)
}

func (s *AndroidAttestationStatus) check(serials []string, now time.Time) error {
	if s == nil || s.serials == nil || now.Before(s.observed) || !now.Before(s.until) {
		return ErrStoreUnavailable
	}
	for _, serial := range serials {
		if s.serials[serial] {
			return ErrPurchaseBinding
		}
	}
	return nil
}
