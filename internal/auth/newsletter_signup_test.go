package auth

import (
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/config"
	"github.com/LowGok/my-chef/internal/email/mailqueue"
	"github.com/LowGok/my-chef/internal/newsletter"
	"github.com/LowGok/my-chef/internal/store"
)

type contactConsent struct {
	Status, Locale, ConsentVersion, Source string
	RequestedUnix, Revision, ProvedOrder   int64
	ConfirmedUnix, WithdrawnUnix           *int64
}

func readContactConsent(t *testing.T, s *store.Store, id int64) contactConsent {
	t.Helper()
	var state contactConsent
	if err := s.DB.Table("newsletter_subscriptions").Where("user_id=?", id).Take(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func contactFixture(t *testing.T, signup *SignUp, address, state string) (*newsletter.Service, store.User, string, string) {
	t.Helper()
	n := &newsletter.Service{Store: signup.Store, Keys: signup.Keys, RateKey: signup.RateKey, Origin: "https://mychef.dev", ConsentVersion: "newsletter-v1", Now: signup.Now}
	if wait, err := n.Request(t.Context(), "192.0.2.41", newsletter.Input{Email: address, Locale: "fr-BE", ConsentVersion: n.ConsentVersion}); err != nil || wait != 0 {
		t.Fatalf("capture request: %d %v", wait, err)
	}
	if worked, err := n.Step(t.Context()); !worked || err != nil {
		t.Fatalf("capture step: %v %v", worked, err)
	}
	var user store.User
	if err := signup.Store.DB.Where("email_key=?", strings.ToLower(address)).Take(&user).Error; err != nil {
		t.Fatal(err)
	}
	var row mailqueue.Record
	if err := signup.Store.DB.Where("key LIKE 'newsletter/%' AND recipient=?", address).Order("id DESC").Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	fields, _, err := mailqueue.OpenProtected(signup.Keys, row, signup.now(), false)
	if err != nil {
		t.Fatal(err)
	}
	confirmation, err := url.Parse(fields["confirm"])
	if err != nil {
		t.Fatal(err)
	}
	withdrawal, err := url.Parse(fields["unsubscribe"])
	if err != nil {
		t.Fatal(err)
	}
	if state != "pending" {
		if err := n.Confirm(t.Context(), confirmation.Fragment); err != nil {
			t.Fatal(err)
		}
	}
	if state == "unsubscribed" {
		if err := n.Unsubscribe(t.Context(), withdrawal.Fragment); err != nil {
			t.Fatal(err)
		}
	}
	return n, user, confirmation.Fragment, withdrawal.Fragment
}

func requestContactSignup(t *testing.T, signup *SignUp, address string) (string, string) {
	t.Helper()
	anonymous, err := New(signup.Store).Rotate(t.Context(), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	details := SignUpDetails{FirstName: "Newsletter", LastName: "Reader", Username: "reader"}
	if wait, err := signup.Request(t.Context(), "192.0.2.42", SignUpRequest{Email: address, SignUpDetails: details}); err != nil || wait != 0 {
		t.Fatalf("signup request: %d %v", wait, err)
	}
	if worked, err := signup.Step(t.Context()); !worked || err != nil {
		t.Fatalf("signup step: %v %v", worked, err)
	}
	return anonymous, signUpLink(t, signup, signup.now())
}

func contactCompletion(proof string) SignUpCompletion {
	return SignUpCompletion{Proof: proof, Password: "newsletter reader app password", SignUpDetails: SignUpDetails{FirstName: "Chosen", LastName: "Profile", Username: "chosen-reader"}}
}

func TestNewsletterSignupPreservesIdentityAndConsent(t *testing.T) {
	exerciseNewsletterSignup(t, false)
}

func TestBoundNewsletterSignupPreservesIdentityAndConsent(t *testing.T) {
	exerciseNewsletterSignup(t, true)
}

func exerciseNewsletterSignup(t *testing.T, migrated bool) {
	t.Helper()
	for _, state := range []string{"pending", "confirmed", "unsubscribed"} {
		t.Run(state, func(t *testing.T) {
			signup, _ := signUpFixture(t)
			n, user, confirmation, withdrawal := contactFixture(t, signup, "reader@example.test", state)
			if migrated {
				journal, err := signup.Store.InitializeLifecycleJournal(t.Context(), signup.Store.Path+".lifecycle")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = journal.Close() }()
				bootstrapContacts(t, signup, journal, n)
			}
			before := readContactConsent(t, signup.Store, user.ID)
			anonymous, proof := requestContactSignup(t, signup, "READER@example.test")
			if _, err := New(signup.Store).Login(t.Context(), user.Email, contactCompletion(proof).Password); !errors.Is(err, ErrCredentials) {
				t.Fatal("contact admitted before signup")
			}
			if err := signup.Complete(t.Context(), anonymous, contactCompletion(proof)); err != nil {
				t.Fatal(err)
			}
			if migrated {
				restartContacts(t, signup, n)
			}
			account, err := New(signup.Store).Login(t.Context(), user.Email, contactCompletion(proof).Password)
			if err != nil || account.ID != user.ID || account.IsNewsletterOnly || account.EmailVerifiedAt == nil || account.Username != "chosen-reader" {
				t.Fatalf("promotion lost identity/profile: %v", err)
			}
			if after := readContactConsent(t, signup.Store, user.ID); !reflect.DeepEqual(before, after) {
				t.Fatalf("signup changed consent: before=%+v after=%+v", before, after)
			}
			if migrated {
				verifyContactSessions(t, signup, account.ID)
			}
			if err := signup.Complete(t.Context(), anonymous, contactCompletion(proof)); !errors.Is(err, ErrSignUpProof) {
				t.Fatalf("completion replay: %v", err)
			}
			if state == "pending" {
				if err := n.Confirm(t.Context(), confirmation); err != nil {
					t.Fatal("pending confirmation lost after promotion", err)
				}
			}
			if state != "unsubscribed" {
				if err := n.Unsubscribe(t.Context(), withdrawal); err != nil {
					t.Fatal("withdrawal lost after promotion", err)
				}
			}
		})
	}
}

func TestAgedRetainedNewsletterContactsPromoteWithoutChangingConsent(t *testing.T) {
	for _, state := range []string{"pending", "unsubscribed", "confirmed"} {
		t.Run(state, func(t *testing.T) {
			signup, now := signUpFixture(t)
			// Create the contact in the past, then return to the normal signup
			// fixture clock so its freshly issued anonymous session stays valid.
			*now = now.Add(-90 * 24 * time.Hour)
			n, contact, _, withdrawal := contactFixture(t, signup, "aged-reader@example.test", state)
			journal, err := signup.Store.InitializeLifecycleJournal(t.Context(), signup.Store.Path+".lifecycle")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = journal.Close() }()
			n.Lifecycle, signup.Lifecycle = journal, journal
			*now = now.Add(90 * 24 * time.Hour)
			if err := n.Sweep(t.Context(), journal, config.NewsletterRetention{NoExpiry: true}, config.NewsletterRetention{NoExpiry: true}, store.AccountDeletionOptions{}); err != nil {
				t.Fatal(err)
			}
			before := readContactConsent(t, signup.Store, contact.ID)
			if before.Status != state {
				t.Fatal("aged contact changed consent", before.Status)
			}
			anonymous, proof := requestContactSignup(t, signup, contact.Email)
			if err := signup.Complete(t.Context(), anonymous, contactCompletion(proof)); err != nil {
				t.Fatal(err)
			}
			account, err := New(signup.Store).Login(t.Context(), contact.Email, contactCompletion(proof).Password)
			if err != nil || account.ID != contact.ID || account.IsNewsletterOnly {
				t.Fatal("aged contact did not keep its original identity", err)
			}
			if after := readContactConsent(t, signup.Store, contact.ID); !reflect.DeepEqual(before, after) {
				t.Fatal("promotion changed retained consent")
			}
			if err := n.Unsubscribe(t.Context(), withdrawal); err != nil {
				t.Fatal(err)
			}
			if after := readContactConsent(t, signup.Store, contact.ID); after.Status != "unsubscribed" {
				t.Fatal("withdrawal did not survive promotion")
			}
		})
	}
}

func TestNewsletterSignupDeletedContactCannotBeReplacedThroughOldProof(t *testing.T) {
	signup, now := signUpFixture(t)
	_, user, _, _ := contactFixture(t, signup, "reader@example.test", "pending")
	anonymous, proof := requestContactSignup(t, signup, user.Email)
	j, err := signup.Store.InitializeLifecycleJournal(t.Context(), signup.Store.Path+".lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	var incarnation string
	if err := signup.Store.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=?", user.ID).Scan(&incarnation); err != nil {
		t.Fatal(err)
	}
	actor := store.NewsletterContactAuthority{UserID: user.ID, EmailKey: user.EmailKey, Incarnation: incarnation, RequestReference: "fixture-confirmed-erasure"}
	if _, err := j.EraseNewsletterContact(t.Context(), actor, signup.RateKey, *now, store.AccountDeletionOptions{}); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(61 * time.Second)
	_, replacement, _, _ := contactFixture(t, signup, user.Email, "pending")
	if err := signup.Complete(t.Context(), anonymous, contactCompletion(proof)); !errors.Is(err, ErrSignUpProof) {
		t.Fatalf("old proof promoted replacement: %v", err)
	}
	var kept store.User
	if err := signup.Store.DB.First(&kept, replacement.ID).Error; err != nil || !kept.IsNewsletterOnly {
		t.Fatal("replacement contact changed", err)
	}
}

func TestNewsletterSignupCaptureAfterProofUsesOneIdentity(t *testing.T) {
	signup, _ := signUpFixture(t)
	anonymous, proof := requestContactSignup(t, signup, "reader@example.test")
	_, user, _, _ := contactFixture(t, signup, "reader@example.test", "pending")
	if err := signup.Complete(t.Context(), anonymous, contactCompletion(proof)); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := signup.Store.DB.Model(&store.User{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatal("duplicate identity", err)
	}
	account, err := New(signup.Store).Login(t.Context(), user.Email, contactCompletion(proof).Password)
	if err != nil || account.ID != user.ID {
		t.Fatal("late capture lost identity", err)
	}
}

func TestNewsletterSignupFailureLeavesContactAndConsentIntact(t *testing.T) {
	for _, scenario := range []string{"expired", "revoked-session", "username-conflict"} {
		t.Run(scenario, func(t *testing.T) {
			signup, now := signUpFixture(t)
			_, user, _, _ := contactFixture(t, signup, "reader@example.test", "confirmed")
			before := readContactConsent(t, signup.Store, user.ID)
			anonymous, proof := requestContactSignup(t, signup, user.Email)
			want := ErrSignUpProof
			switch scenario {
			case "expired":
				*now = now.Add(25 * time.Hour)
			case "revoked-session":
				if err := New(signup.Store).Revoke(t.Context(), anonymous); err != nil {
					t.Fatal(err)
				}
				want = ErrSession
			case "username-conflict":
				if _, err := New(signup.Store).Register(t.Context(), Registration{Email: "other@example.test", Username: "chosen-reader", FirstName: "Existing", LastName: "Account", Password: "other fixture account password"}); err != nil {
					t.Fatal(err)
				}
				want = ErrConflict
			}
			if err := signup.Complete(t.Context(), anonymous, contactCompletion(proof)); !errors.Is(err, want) {
				t.Fatalf("failure contract: %v", err)
			}
			var kept store.User
			if err := signup.Store.DB.First(&kept, user.ID).Error; err != nil || !kept.IsNewsletterOnly || kept.Password != "" {
				t.Fatal("failed signup changed contact", err)
			}
			if after := readContactConsent(t, signup.Store, user.ID); !reflect.DeepEqual(before, after) {
				t.Fatal("failed signup changed consent")
			}
		})
	}
}

func TestNewsletterSignupQueuedBeforeErasureRequiresFreshRequest(t *testing.T) {
	signup, now := signUpFixture(t)
	_, user, _, _ := contactFixture(t, signup, "reader@example.test", "pending")
	details := SignUpDetails{FirstName: "Queued", LastName: "Reader", Username: "queued-reader"}
	if _, err := signup.Request(t.Context(), "192.0.2.62", SignUpRequest{Email: user.Email, SignUpDetails: details}); err != nil {
		t.Fatal(err)
	}
	j, err := signup.Store.InitializeLifecycleJournal(t.Context(), signup.Store.Path+".lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	var incarnation string
	if err := signup.Store.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=?", user.ID).Scan(&incarnation); err != nil {
		t.Fatal(err)
	}
	if _, err := j.EraseNewsletterContact(t.Context(), store.NewsletterContactAuthority{UserID: user.ID, EmailKey: user.EmailKey, Incarnation: incarnation, RequestReference: "before-queued-signup"}, signup.RateKey, *now, store.AccountDeletionOptions{}); err != nil {
		t.Fatal(err)
	}
	if worked, err := signup.Step(t.Context()); !worked || err != nil {
		t.Fatal(err)
	}
	var messages int
	if err := signup.Store.SQL.QueryRow("SELECT count(*) FROM email_outbox WHERE template=?", mailqueue.SignUpProofTemplate).Scan(&messages); err != nil || messages != 0 {
		t.Fatalf("pre-erasure signup issued a fresh proof: %d %v", messages, err)
	}
	*now = now.Add(61 * time.Second)
	anonymous, proof := requestContactSignup(t, signup, user.Email)
	if err := signup.Complete(t.Context(), anonymous, contactCompletion(proof)); err != nil {
		t.Fatal("fresh request did not recover", err)
	}
}

func bootstrapContacts(t *testing.T, signup *SignUp, j *store.LifecycleJournal, service *newsletter.Service) {
	t.Helper()
	key, err := store.DeriveNewsletterIdentityKey(signup.RateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.BackfillNewsletterIdentities(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	if err := j.CleanupNewsletterFiles(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := j.CheckReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := j.ValidateNewsletterIdentities(t.Context()); err != nil {
		t.Fatal(err)
	}
	signup.Lifecycle, service.Lifecycle = j, j
}

func restartContacts(t *testing.T, signup *SignUp, service *newsletter.Service) {
	t.Helper()
	ctx := t.Context()
	path := signup.Store.Path
	if err := signup.Lifecycle.Close(); err != nil {
		t.Fatal(err)
	}
	if err := signup.Store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	key, err := store.DeriveNewsletterIdentityKey(signup.RateKey)
	if err != nil {
		t.Fatal(err)
	}
	if bound, err := reopened.ConfigureNewsletterIdentityIfBound(ctx, key); err != nil || !bound {
		t.Fatal("lost authority after restart", err)
	}
	j, err := reopened.OpenLifecycleJournal(ctx, path+".lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	if err := j.CheckReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err := j.ValidateNewsletterIdentities(ctx); err != nil {
		t.Fatal(err)
	}
	signup.Store, service.Store = reopened, reopened
	signup.Lifecycle, service.Lifecycle = j, j
}

func verifyContactSessions(t *testing.T, signup *SignUp, id int64) {
	t.Helper()
	ctx := t.Context()
	m := New(signup.Store)
	previous, err := m.Rotate(ctx, &id, "")
	if err != nil {
		t.Fatal(err)
	}
	current, err := m.Rotate(ctx, &id, previous)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Load(ctx, previous); !errors.Is(err, ErrSession) {
		t.Fatal("rotated browser cookie survived", err)
	}
	if session, err := m.Load(ctx, current); err != nil || session.UserID == nil || *session.UserID != id {
		t.Fatal("browser owner lost", err)
	}
	for _, platform := range []string{"android", "ios"} {
		seed, err := m.Rotate(ctx, &id, "")
		if err != nil {
			t.Fatal(err)
		}
		first, err := m.NativeBind(ctx, seed, platform, "")
		if err != nil {
			t.Fatal(platform, err)
		}
		next, err := m.NativeRefresh(ctx, first.RefreshToken)
		if err != nil {
			t.Fatal(platform, err)
		}
		if _, err := m.NativeLoad(ctx, first.AccessToken); !errors.Is(err, ErrSession) {
			t.Fatal("rotated access survived", platform, err)
		}
		active, err := m.NativeLoad(ctx, next.AccessToken)
		if err != nil || active.Session.UserID == nil || *active.Session.UserID != id {
			t.Fatal("native owner changed", platform, err)
		}
	}
}
