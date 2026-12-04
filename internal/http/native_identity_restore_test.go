package httpapi

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/store"
)

func TestRestoredSnapshotCannotReopenNativePilot(t *testing.T) {
	for _, syncWindow := range []bool{false, true} {
		name := "active snapshot"
		if syncWindow {
			name = "snapshot with sync window"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			a, h := testAPI(t)
			journalPath := a.Store.Path + ".lifecycle"
			journal, err := a.Store.InitializeLifecycleJournal(ctx, journalPath)
			if err != nil {
				t.Fatal(err)
			}
			if err = journal.Close(); err != nil {
				t.Fatal(err)
			}
			preview := nativeFixtureLogin(t, a, h)
			originalProfile := callNative(h, "GET", "/profile", "", preview.AccessToken)
			account := originalProfile.Header().Get("X-MyChef-User")
			if originalProfile.Code != http.StatusOK || account == "" {
				t.Fatal("original account missing", originalProfile.Code)
			}
			const week = "/shopping/2026-11-16"
			shopping := callNative(h, "GET", week, "", preview.AccessToken)
			if shopping.Code != http.StatusOK {
				t.Fatal("failed to load original shopping", shopping.Code)
			}
			var list map[string]any
			if err := json.Unmarshal(shopping.Body.Bytes(), &list); err != nil {
				t.Fatal(err)
			}
			list["items"] = []any{map[string]any{"id": "fixture-oats", "name": "Fixture oats", "state": "buy", "manual": true, "contributions": []any{}}}
			encoded, err := json.Marshal(list)
			if err != nil {
				t.Fatal(err)
			}
			saved := callNative(h, "PUT", week, string(encoded), preview.AccessToken)
			if saved.Code != http.StatusOK {
				t.Fatal("failed to save synthetic shopping", saved.Code)
			}
			now := time.Now()
			policy, err := a.Store.SetNativeIdentityPolicy(ctx, 0, true, 0, now)
			if err != nil {
				t.Fatal(err)
			}
			if syncWindow {
				policy, err = a.Store.SetNativeIdentityPolicy(ctx, policy.Revision, false, now.Add(time.Hour).Unix(), now)
				if err != nil || policy.SyncUntil == 0 {
					t.Fatal("sync window was not saved", err)
				}
			}
			dir := t.TempDir()
			snapshot := filepath.Join(dir, "snapshot.db")
			if err := a.Store.Backup(ctx, snapshot); err != nil {
				t.Fatal(err)
			}
			withdrawn, err := a.Store.SetNativeIdentityPolicy(ctx, policy.Revision, false, 0, now)
			if err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(dir, "isolated.db")
			if err = store.Restore(ctx, snapshot, destination, store.AccountRestoreOptions{JournalPath: journalPath}); err != nil {
				t.Fatal(err)
			}
			restored, err := store.Open(destination, false)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := restored.Close(); err != nil {
					t.Error(err)
				}
			}()
			actual, err := restored.NativeIdentityPolicy(ctx)
			if err != nil || actual != withdrawn {
				t.Errorf("restored stale authority: %+v, want %+v (%v)", actual, withdrawn, err)
			}
			restoredAPI := New(restored, nil, a.Config, a.Logger)
			restoredAPI.Config.NativeAppIngress = true
			h = restoredAPI.Handler(nil)
			if got := callAppNative(h, "POST", "/session", `{"platform":"android"}`, "").Code; got != http.StatusServiceUnavailable {
				t.Errorf("restored pilot sign-in returned %d", got)
			}
			if got := callNative(h, "GET", "/profile", "", preview.AccessToken).Code; got != http.StatusUnauthorized {
				t.Fatalf("restore retained old native bearer, status %d", got)
			}
			anon := nativeReply(t, callNative(h, "POST", "/session", `{"platform":"ios"}`, ""), 201)
			newPreview := nativeReply(t, callNative(h, "POST", "/login", `{"email":"native-http@example.test","password":"Garden native 2026!"}`, anon.AccessToken), 200)
			profile := callNative(h, "GET", "/profile", "", newPreview.AccessToken)
			if profile.Code != http.StatusOK || profile.Header().Get("X-MyChef-User") != account {
				t.Fatal("fresh Preview sign-in lost its account", profile.Code)
			}
			restoredShopping := callNative(h, "GET", week, "", newPreview.AccessToken)
			if restoredShopping.Code != http.StatusOK || saved.Body.String() != restoredShopping.Body.String() {
				t.Fatal("restore lost synced shopping", restoredShopping.Code)
			}
		})
	}
}
