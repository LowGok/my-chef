package billing

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPublicAppleCallbackRequiresProtectedDurableIntake(t *testing.T) {
	db, unstarted, now := fixture(t)
	ctx := t.Context()
	j, err := StartRuntime(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	offer := Offer{Store: Apple, Environment: Production, App: AppSandboxBundle, Product: "premium-monthly", Interval: Monthly}
	scope := sha256.Sum256([]byte("disposable approved release"))
	revision, err := j.ChangePublicCheckout(ctx, 0, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	const family = "0123456789abcdef0123456789abcdef"
	a, err := j.ReservePublicCheckout(ctx, owner, family, offer, revision, scope, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.authorizePublicCheckout(ctx, j.db, owner, family, a, offer, revision, scope, now); err != nil {
		t.Fatal(err)
	}
	if _, err := j.ChangePublicCheckout(ctx, revision, [sha256.Size]byte{}, false); err != nil {
		t.Fatal(err)
	}
	legacy, err := j.Reserve(ctx, strings.Repeat("3", 32), Production, Apple, Monthly, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Launch(ctx, legacy, now); err != nil {
		t.Fatal(err)
	}
	roots, chain, key := appleChainFixture(t, now, true)
	cfg := AppleConfig{BundleID: AppSandboxBundle, AppAppleID: publicAppleAppRecord, GroupID: "group-1", Environment: Production,
		Issuer: "00000000-0000-0000-0000-000000000001", KeyID: "ABCDEFGHIJ", Key: key, Roots: roots,
		Products: map[string]Interval{offer.Product: Monthly, "premium-yearly": Annual}}
	p, err := NewAppleProvider(cfg, &http.Client{Transport: appleTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("notification intake made an outbound request")
		return nil, nil
	})}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.PublicNotificationHandler(ctx, unstarted); err == nil {
		t.Fatal("unstarted journal prepared a public callback")
	}
	copied := *p
	copied.cfg.AppAppleID++
	if _, err := copied.PublicNotificationHandler(ctx, j); err == nil {
		t.Fatal("another store record prepared the public callback")
	}
	handler, err := p.PublicNotificationHandler(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	payload := func(ref, binding, env string, appID int64) string {
		t.Helper()
		header := map[string]any{"alg": "ES256", "x5c": chain}
		data := map[string]any{"appAppleId": appID, "bundleId": AppSandboxBundle, "environment": env}
		kind := "TEST"
		if ref != "" {
			kind = "SUBSCRIBED"
			data["signedTransactionInfo"] = appleSignFixture(t, header, map[string]any{
				"bundleId": AppSandboxBundle, "environment": env, "appAccountToken": binding,
				"transactionId": ref, "productId": offer.Product, "subscriptionGroupIdentifier": "group-1",
				"type": "Auto-Renewable Subscription", "signedDate": now.UnixMilli(),
			}, key)
		}
		signed := appleSignFixture(t, header, map[string]any{
			"notificationUUID": "99887766-5544-4321-8123-4567890abc01", "notificationType": kind,
			"version": "2.0", "signedDate": now.UnixMilli(), "data": data,
		}, key)
		raw, err := json.Marshal(map[string]string{"signedPayload": signed})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	expect := func(body string, code, queued int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/fixture/public-apple-notification", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != code || rec.Body.Len() != 0 {
			t.Fatalf("unexpected callback response: status=%d length=%d", rec.Code, rec.Body.Len())
		}
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM billing_apple_notices").Scan(&count); err != nil || count != queued {
			t.Fatal("unexpected journal depth", count, err)
		}
	}
	expect(payload("", "", "Production", publicAppleAppRecord), 204, 0)
	unscoped := appleSignFixture(t, map[string]any{"alg": "ES256", "x5c": chain}, map[string]any{
		"notificationUUID": "99887766-5544-4321-8123-4567890abc01", "notificationType": "TEST",
		"version": "2.0", "signedDate": now.UnixMilli(),
	}, key)
	raw, err := json.Marshal(map[string]string{"signedPayload": unscoped})
	if err != nil {
		t.Fatal(err)
	}
	expect(string(raw), 400, 0)
	expect(payload("123", a.Binding, "Sandbox", publicAppleAppRecord), 400, 0)
	expect(payload("123", a.Binding, "Production", publicAppleAppRecord+1), 400, 0)
	expect(payload("123", "", "Production", publicAppleAppRecord), 400, 0)
	expect(payload("123", legacy.Binding, "Production", publicAppleAppRecord), 400, 0)
	valid := payload("123", a.Binding, "Production", publicAppleAppRecord)
	rotated := cfg
	rotated.Products = map[string]Interval{"new-monthly": Monthly, "premium-yearly": Annual}
	missingPin, err := NewAppleProvider(rotated, nil, p.now)
	if err != nil {
		t.Fatal(err)
	}
	handler, err = missingPin.PublicNotificationHandler(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	expect(payload("123", legacy.Binding, "Production", publicAppleAppRecord), 204, 0)
	expect(valid, 503, 0)
	var envelope struct {
		SignedPayload string `json:"signedPayload"`
	}
	if err := json.Unmarshal([]byte(valid), &envelope); err != nil {
		t.Fatal(err)
	}
	history, err := missingPin.verifiedNotice(envelope.SignedPayload, now, false)
	if err != nil || history == nil {
		t.Fatal("history parser lost the signed, potentially owned purchase", err)
	}
	cursor, err := missingPin.historyCursor(ctx, j, now)
	if err != nil || cursor.End == 0 {
		t.Fatal("history cursor did not initialize", err)
	}
	if err = missingPin.persistHistoryPage(ctx, j, cursor, "", []AppleNotice{*history}, now); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatal("an unconfigured original SKU did not keep history retryable", err)
	}
	if after, err := missingPin.historyCursor(ctx, j, now); err != nil || after != cursor {
		t.Fatal("history cursor advanced past a paid purchase with an absent SKU pin", err)
	}
	rotated.HistoricalProducts = map[string]Interval{offer.Product: Monthly}
	recovered, err := NewAppleProvider(rotated, nil, p.now)
	if err != nil {
		t.Fatal(err)
	}
	handler, err = recovered.PublicNotificationHandler(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER fixture_failed_notice BEFORE INSERT ON billing_apple_notices
		BEGIN SELECT RAISE(ABORT, 'fixture write failure'); END`); err != nil {
		t.Fatal(err)
	}
	expect(valid, 503, 0)
	if _, err := db.ExecContext(ctx, `DROP TRIGGER fixture_failed_notice`); err != nil {
		t.Fatal(err)
	}
	expect(valid, 204, 1)
	expect(valid, 204, 1)
	history, err = recovered.verifiedNotice(envelope.SignedPayload, now, false)
	if err != nil || history == nil {
		t.Fatal("recovered history could not bind the historical product", err)
	}
	if err := recovered.persistHistoryPage(ctx, j, cursor, "", []AppleNotice{*history}, now); err != nil {
		t.Fatal("correcting the historical product did not reopen the history window", err)
	}
	if after, err := recovered.historyCursor(ctx, j, now); err != nil || after.Through != cursor.End || after.End != 0 {
		t.Fatal("history cursor did not advance after durable duplicate retention", err)
	}
	expect(payload("124", a.Binding, "Production", publicAppleAppRecord), 400, 1)
	if period, err := j.Active(ctx, owner, Production, now); err != nil || period != nil {
		t.Fatal("notification intake granted Premium", err)
	}
	if _, err := StartRuntime(ctx, db); err != nil {
		t.Fatal(err)
	}
	expect(valid, 503, 1)
}

func TestAppleCallbackAcknowledgesOnlyVerifiedAndRetainedWork(t *testing.T) {
	db, j, now := fixture(t)
	ctx := t.Context()
	a, err := j.Reserve(ctx, owner, Sandbox, Apple, Monthly, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Launch(ctx, a, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	roots, chain, key := appleChainFixture(t, now, true)
	_, _, otherKey := appleChainFixture(t, now, false)
	p, err := NewAppleProvider(AppleConfig{BundleID: "com.example.preview", GroupID: "group-1", Environment: Sandbox,
		Issuer: "00000000-0000-0000-0000-000000000001", KeyID: "ABCDEFGHIJ", Key: key, Roots: roots,
		Products: map[string]Interval{"premium-monthly": Monthly, "premium-yearly": Annual}},
		&http.Client{Transport: appleTransport(func(*http.Request) (*http.Response, error) {
			t.Fatal("callback must retain work before fetching authoritative store state")
			return nil, nil
		})}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	handler := p.NotificationHandler(j)
	payload := func(ref, binding, env string, wrongSignature bool) string {
		header := map[string]any{"alg": "ES256", "x5c": chain}
		tx := map[string]any{"bundleId": "com.example.preview", "environment": env, "appAccountToken": binding,
			"transactionId": ref, "productId": "premium-monthly", "subscriptionGroupIdentifier": "group-1",
			"type": "Auto-Renewable Subscription", "signedDate": now.UnixMilli()}
		signer := key
		if wrongSignature {
			signer = otherKey
		}
		inner := appleSignFixture(t, header, tx, signer)
		signed := appleSignFixture(t, header, map[string]any{
			"notificationUUID": "99887766-5544-4321-8123-4567890abc01", "notificationType": "SUBSCRIBED",
			"version": "2.0", "signedDate": now.UnixMilli(), "data": map[string]any{
				"bundleId": "com.example.preview", "environment": env, "signedTransactionInfo": inner,
			}}, key)
		raw, err := json.Marshal(map[string]string{"signedPayload": signed})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	expect := func(method, media, body string, code, queued int) {
		t.Helper()
		req := httptest.NewRequest(method, "/fixture/apple-notification", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", media)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != code || rec.Body.Len() != 0 {
			t.Fatalf("unexpected callback response: status %d, body length %d", rec.Code, rec.Body.Len())
		}
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM billing_apple_notices").Scan(&count); err != nil || count != queued {
			t.Fatal("unexpected journal depth", count, err)
		}
	}
	const media = "application/json"
	valid := payload("123", a.Binding, "Sandbox", false)
	expect(http.MethodGet, media, valid, 405, 0)
	expect(http.MethodPost, "text/plain", valid, 415, 0)
	expect(http.MethodPost, media, strings.Repeat("x", 65<<10), 413, 0)
	expect(http.MethodPost, media, valid+"{}", 400, 0)
	expect(http.MethodPost, media, `{"signedPayload":"not signed"}`, 400, 0)
	expect(http.MethodPost, media, payload("123", a.Binding, "Sandbox", true), 400, 0)
	expect(http.MethodPost, media, payload("123", a.Binding, "Production", false), 400, 0)
	expect(http.MethodPost, media, payload("123", "99887766-5544-4321-8123-4567890abc02", "Sandbox", false), 204, 0)

	if _, err := db.ExecContext(ctx, `CREATE TRIGGER fixture_failed_notice BEFORE INSERT ON billing_apple_notices
		BEGIN SELECT RAISE(ABORT, 'fixture write failure'); END`); err != nil {
		t.Fatal(err)
	}
	expect(http.MethodPost, media, valid, 503, 0)
	if _, err := db.ExecContext(ctx, `DROP TRIGGER fixture_failed_notice`); err != nil {
		t.Fatal(err)
	}
	expect(http.MethodPost, media+"; charset=utf-8", valid, 204, 1)
	handler = p.NotificationHandler(NewJournal(db))
	expect(http.MethodPost, media, valid, 204, 1)
	expect(http.MethodPost, media, payload("124", a.Binding, "Sandbox", false), 400, 1)
	if period, err := j.Active(ctx, owner, Sandbox, now); err != nil || period != nil {
		t.Fatal("callback granted Premium without reading current Apple state", err)
	}
}
