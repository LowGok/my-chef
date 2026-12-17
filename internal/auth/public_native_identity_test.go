package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/store"
)

func TestOrdinaryPublicNativeSessionsStayInTheirIngress(t *testing.T) {
	s := openPasswordTestStore(t)
	m := New(s)
	owner := usernamePolicyRegister(t, m, "public-identity@example.test", "Public identity")
	const password = "synthetic pantry account password"

	public := WithNativeIdentity(t.Context(), store.PublicNativeLane)
	closed := WithNativeIdentityPolicy(public, 0, 0)
	if _, err := m.NativeStart(closed, "android"); !errors.Is(err, ErrNativeIdentityPolicy) {
		t.Fatalf("ordinary public session started while closed: %v", err)
	}
	policy, err := s.SetPublicNativeIdentityPolicy(t.Context(), 0, true, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.NativeStart(public, "android"); !errors.Is(err, ErrNativeIdentityPolicy) {
		t.Fatalf("public session started without bound ingress authority: %v", err)
	}
	lanes := []string{"preview", "app", store.PublicNativeLane}
	trusted := map[string]context.Context{
		"preview":    t.Context(),
		"app":        WithNativeIdentityPolicy(WithNativeIdentity(t.Context(), "app"), 2, 0),
		"public-app": WithNativeIdentityPolicy(public, policy.Revision, 0),
	}
	sessions := make(map[string]NativeTokens)
	for _, lane := range lanes {
		ctx := trusted[lane]
		start, err := m.NativeStart(ctx, "android")
		if err != nil {
			t.Fatalf("%s cannot start a separate installation family: %v", lane, err)
		}
		old, err := m.NativeLoad(ctx, start.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		_, anchor, err := m.LoginSession(ctx, owner.Email, password, start.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		signed, err := m.NativeBind(ctx, anchor, "android", old.FamilyID)
		if err != nil {
			t.Fatal(err)
		}
		sessions[lane] = signed
	}
	for from, tokens := range sessions {
		for _, toward := range lanes {
			if toward == from {
				continue
			}
			if _, err := m.NativeLoad(trusted[toward], tokens.AccessToken); !errors.Is(err, ErrSession) {
				t.Fatalf("%s access was not refused at %s: %v", from, toward, err)
			}
			if _, err := m.NativeRefresh(trusted[toward], tokens.RefreshToken); !errors.Is(err, ErrSession) {
				t.Fatalf("%s refresh was not refused at %s: %v", from, toward, err)
			}
		}
		refreshed, err := m.NativeRefresh(trusted[from], tokens.RefreshToken)
		if err != nil {
			t.Fatalf("cross-ingress checks consumed a valid %s refresh: %v", from, err)
		}
		signed, err := m.NativeLoad(trusted[from], refreshed.AccessToken)
		if err != nil || signed.Session.UserID == nil || *signed.Session.UserID != owner.ID || signed.IdentityLane != from {
			t.Fatalf("%s refresh lost verified account or original authority: %v", from, err)
		}
		sessions[from] = refreshed
		if from == store.PublicNativeLane {
			reopened := WithNativeIdentityPolicy(public, policy.Revision+1, 0)
			if _, err := m.NativeLoad(reopened, refreshed.AccessToken); !errors.Is(err, ErrNativeIdentityPolicy) {
				t.Fatalf("an older public epoch retained authority: %v", err)
			}
			var row store.NativeFamily
			if err := s.DB.First(&row, "id=?", signed.FamilyID).Error; err != nil || row.IdentityLane != from || row.IdentityRevision != policy.Revision {
				t.Fatalf("public authority was not stored independently: %v", err)
			}
		}
	}

	publicTokens := sessions[store.PublicNativeLane]
	paused, err := s.SetPublicNativeIdentityPolicy(t.Context(), policy.Revision, false, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPublicNativeIdentityPolicy(t.Context(), policy.Revision, true, 0, time.Now()); err == nil {
		t.Fatal("stale policy write reopened public authority")
	}
	if _, err := m.NativeLoad(trusted[store.PublicNativeLane], publicTokens.AccessToken); !errors.Is(err, ErrNativeIdentityPolicy) {
		t.Fatalf("old public access survived cutoff: %v", err)
	}
	if _, err := m.NativeRefresh(trusted[store.PublicNativeLane], publicTokens.RefreshToken); !errors.Is(err, ErrNativeIdentityPolicy) {
		t.Fatalf("old public refresh survived cutoff: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(s.Path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if err := reopened.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	current, err := reopened.PublicNativeIdentityPolicy(t.Context())
	if err != nil || current != paused {
		t.Fatalf("same-schema restart lost closed public authority: %+v %v", current, err)
	}
	m = New(reopened)
	opened, err := reopened.SetPublicNativeIdentityPolicy(t.Context(), current.Revision, true, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	newPublic := WithNativeIdentityPolicy(public, opened.Revision, 0)
	if _, err := m.NativeRefresh(newPublic, publicTokens.RefreshToken); !errors.Is(err, ErrNativeIdentityPolicy) {
		t.Fatalf("reopened policy revived an old public epoch: %v", err)
	}
	if _, err := m.NativeStart(newPublic, "android"); err != nil {
		t.Fatalf("reopened public policy rejected new authority: %v", err)
	}
	for _, privateLane := range []string{"preview", "app"} {
		if _, err := m.NativeRefresh(trusted[privateLane], sessions[privateLane].RefreshToken); err != nil {
			t.Fatalf("public pause and reopen consumed %s refresh: %v", privateLane, err)
		}
	}
}
