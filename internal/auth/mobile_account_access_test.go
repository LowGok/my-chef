package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/email/mailqueue"
)

func TestRestrictedMobileConfirmationLostReply(t *testing.T) {
	change, now, owner, cookie := changeFixture(t, false)
	*now = time.Now().UTC()
	ctx := t.Context()
	m := New(change.Store)
	session, err := m.NativeBind(ctx, cookie, "android", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.Register(ctx, Registration{Email: "other@fixture.test", Username: "other", FirstName: "Other", LastName: "Fixture", Password: changeFixturePassword})
	if err != nil {
		t.Fatal(err)
	}
	wrong := recoverySession(t, m, &other.ID)
	verification := &EmailVerification{SignUp: change.SignUp}
	issue := func() string {
		t.Helper()
		if wait, err := verification.Resend(ctx, owner.ID, session.AccessToken, "192.0.2.82"); err != nil || wait != 0 {
			t.Fatal("resend failed")
		}
		return deliveredChangeProof(t, change, *now, mailqueue.EmailVerificationTemplate, "link")
	}
	old := issue()
	*now = now.Add(2 * time.Minute)
	fresh := issue()
	if _, _, err := verification.Confirm(ctx, owner.ID, session.AccessToken, old); !errors.Is(err, ErrEmailProof) {
		t.Fatal("superseded proof accepted")
	}
	if _, _, err := verification.Confirm(ctx, other.ID, wrong, fresh); !errors.Is(err, ErrEmailProof) {
		t.Fatal("wrong customer accepted")
	}
	// Drop the replacement cookie to simulate losing the reply after commit.
	if _, _, err := verification.Confirm(ctx, owner.ID, session.AccessToken, fresh); err != nil {
		t.Fatal("matching customer failed")
	}
	if _, err := m.NativeLoad(ctx, session.AccessToken); !errors.Is(err, ErrSession) {
		t.Fatal("old access survived")
	}
	if _, err := m.NativeRefresh(ctx, session.RefreshToken); !errors.Is(err, ErrSession) {
		t.Fatal("old refresh survived")
	}
	current, _, err := m.LoginSession(ctx, owner.Email, changeFixturePassword, recoverySession(t, m, nil))
	if err != nil || current.ID != owner.ID || current.EmailVerifiedAt == nil {
		t.Fatal("fresh login did not recover verified owner")
	}
	if _, _, err := verification.Confirm(ctx, owner.ID, recoverySession(t, m, &owner.ID), fresh); !errors.Is(err, ErrEmailProof) {
		t.Fatal("replayed link accepted")
	}
}

func TestRestrictedMobileConfirmationDeadline(t *testing.T) {
	change, now, owner, _ := changeFixture(t, false)
	*now = time.Now().UTC()
	m := New(change.Store)
	verification := &EmailVerification{SignUp: change.SignUp}
	if wait, err := verification.Resend(t.Context(), owner.ID, recoverySession(t, m, &owner.ID), "192.0.2.82"); err != nil || wait != 0 {
		t.Fatal("resend failed")
	}
	proof := deliveredChangeProof(t, change, *now, mailqueue.EmailVerificationTemplate, "link")
	*now = now.Add(24 * time.Hour)
	if _, _, err := verification.Confirm(t.Context(), owner.ID, recoverySession(t, m, &owner.ID), proof); !errors.Is(err, ErrEmailProof) {
		t.Fatal("expired link accepted or session expired first", err)
	}
}
