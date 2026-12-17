package httpapi

import (
	"errors"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicReviewerOperatorPermitBindsSyntheticAccountAndProcess(t *testing.T) {
	a, _ := testAPI(t)
	seed := func(username, address string) (int64, string) {
		t.Helper()
		u, err := a.Auth.Register(t.Context(), auth.Registration{Email: address, Username: username,
			Password: "Fixture reviewer 2026!", FirstName: "Fixture", LastName: "Reviewer"})
		if err != nil {
			t.Fatal("could not seed synthetic account", err)
		}
		if err = a.Store.DB.Model(&store.User{}).Where("user_id = ?", u.ID).Update("email_verified_at", time.Now().Unix()).Error; err != nil {
			t.Fatal("could not verify fixture", err)
		}
		profile, err := a.Store.AccountProfile(t.Context(), u)
		if err != nil {
			t.Fatal(err)
		}
		return u.ID, profile.AccountInstance
	}
	reviewer, incarnation := seed("storefixture", "storefixture@reviewer.mychef.test")
	ordinary, ordinaryIncarnation := seed("regularfixture", "regularfixture@example.test")
	end := time.Now().Add(time.Hour).Unix()
	control := newPublicReviewerControl(a.Store, publicReviewerAccount{id: reviewer, incarnation: incarnation})
	initial := control.Status()
	if initial.Active || initial.Revision != 0 || initial.Instance == "" {
		t.Fatalf("bad initial status: %+v", initial)
	}
	permit := PublicReviewerPermit{Instance: initial.Instance, ExpectedRevision: 0, ClosesAtUnix: end}
	wrong := newPublicReviewerControl(a.Store, publicReviewerAccount{id: ordinary, incarnation: ordinaryIncarnation})
	permitForWrong := permit
	permitForWrong.Instance = wrong.Status().Instance
	if _, err := wrong.Change(t.Context(), permitForWrong); !errors.Is(err, ErrPublicReviewerPermit) {
		t.Fatal("ordinary account was admitted", err)
	}
	active, err := control.Change(t.Context(), permit)
	if err != nil || !active.Active || active.Revision != 1 || active.ClosesAtUnix != end {
		t.Fatalf("synthetic account could not enter review: %+v %v", active, err)
	}
	if _, err = control.Change(t.Context(), permit); !errors.Is(err, ErrPublicReviewerPermit) {
		t.Fatal("a stale permit was replayed", err)
	}
	ordinaryPermit := PublicOrdinaryPermit{Instance: initial.Instance, ExpectedRevision: 0, Active: true}
	if _, err := control.ChangeOrdinary(t.Context(), ordinaryPermit); !errors.Is(err, ErrPublicOrdinaryPermit) {
		t.Fatal("ordinary policy overlapped with the active reviewer permit")
	}

	newProcess := newPublicReviewerControl(a.Store, publicReviewerAccount{id: reviewer, incarnation: incarnation})
	if _, err = newProcess.Change(t.Context(), permit); !errors.Is(err, ErrPublicReviewerPermit) || newProcess.Status().Active {
		t.Fatal("a permit crossed a process restart", err)
	}
	closed, err := control.Change(t.Context(), PublicReviewerPermit{Instance: initial.Instance, ExpectedRevision: 1})
	if err != nil || closed.Active || closed.Revision != 2 || closed.ClosesAtUnix != 0 {
		t.Fatalf("reviewer withdrawal failed: %+v %v", closed, err)
	}
	permit.ExpectedRevision, permit.ClosesAtUnix = 2, time.Now().Add(-time.Minute).Unix()
	if _, err = control.Change(t.Context(), permit); !errors.Is(err, ErrPublicReviewerPermit) {
		t.Fatal("expired reviewer authorization was accepted", err)
	}
	opened, err := control.ChangeOrdinary(t.Context(), ordinaryPermit)
	if err != nil || !opened.Active || opened.Revision != 1 {
		t.Fatalf("ordinary transition after reviewer withdrawal failed: %+v %v", opened, err)
	}
	permit.ClosesAtUnix = end
	if _, err := control.Change(t.Context(), permit); !errors.Is(err, ErrPublicReviewerPermit) {
		t.Fatal("reviewer permit overlapped with the open ordinary policy")
	}
}
