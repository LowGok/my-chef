package store

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func newsletterContactFixture(t *testing.T) (*Store, *LifecycleJournal, NewsletterContactAuthority) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "contact.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	u := User{Email: "privacy@example.test", Username: "internal-placeholder", IsNewsletterOnly: true}
	if err := s.DB.Create(&u).Error; err != nil {
		t.Fatal(err)
	}
	j, err := s.InitializeLifecycleJournal(t.Context(), s.Path+".lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	var incarnation string
	if err := s.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=?", u.ID).Scan(&incarnation); err != nil {
		t.Fatal(err)
	}
	return s, j, NewsletterContactAuthority{UserID: u.ID, EmailKey: u.EmailKey, Incarnation: incarnation, RequestReference: "verified-test-request"}
}

func TestNewsletterOperatorExportAndErasure(t *testing.T) {
	s, j, actor := newsletterContactFixture(t)
	data, err := s.ExportNewsletterContact(t.Context(), actor)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if json.Unmarshal(data, &document) != nil || document["email"] != "privacy@example.test" {
		t.Fatal("wrong contact export")
	}
	if bytes.Contains(data, []byte("internal-placeholder")) || bytes.Contains(data, []byte("password")) {
		t.Fatal("credential fields in contact export")
	}
	result, err := j.EraseNewsletterContact(t.Context(), actor, bytes.Repeat([]byte{8}, 32), time.Now(), AccountDeletionOptions{})
	if err != nil || result.Operation == "" {
		t.Fatal("contact erasure failed", err)
	}
	var count int
	if err := s.SQL.QueryRow("SELECT count(*) FROM users").Scan(&count); err != nil || count != 0 {
		t.Fatal("contact survived", err)
	}
	if err := s.SQL.QueryRow("SELECT count(*) FROM newsletter_erasures").Scan(&count); err != nil || count != 1 {
		t.Fatal("missing stale-job cutoff", err)
	}
	var state string
	if err := j.store.SQL.QueryRow("SELECT state FROM lifecycle_deletions WHERE operation=?", result.Operation).Scan(&state); err != nil || state != "committed" {
		t.Fatal("missing independent deletion receipt", err)
	}
}

func TestNewsletterOperatorRejectsStaleOrPromotedIdentity(t *testing.T) {
	for _, scenario := range []string{"email", "incarnation", "promoted", "unverified-request"} {
		t.Run(scenario, func(t *testing.T) {
			s, j, actor := newsletterContactFixture(t)
			switch scenario {
			case "email":
				actor.EmailKey = "other@example.test"
			case "incarnation":
				actor.Incarnation = "00000000000000000000000000000000"
			case "promoted":
				if err := s.DB.Exec("UPDATE users SET isNewsletterOnly=0 WHERE user_id=?", actor.UserID).Error; err != nil {
					t.Fatal(err)
				}
			case "unverified-request":
				actor.RequestReference = ""
			}
			if _, err := s.ExportNewsletterContact(t.Context(), actor); err == nil {
				t.Fatal("invalid export authority accepted")
			}
			if _, err := j.EraseNewsletterContact(t.Context(), actor, bytes.Repeat([]byte{8}, 32), time.Now(), AccountDeletionOptions{}); err == nil {
				t.Fatal("invalid erase authority accepted")
			}
			var count int
			if err := s.SQL.QueryRow("SELECT count(*) FROM users").Scan(&count); err != nil || count != 1 {
				t.Fatal("refused request removed an identity")
			}
		})
	}
}

func TestBoundAccountMismatchedOwner(t *testing.T) {
	for _, stage := range []string{"original", "epoch", "class", "incarnation", "missing", "decision"} {
		t.Run(stage, func(t *testing.T) {
			s, j, actor := accountDeletionFixture(t)
			ctx := t.Context()
			var initial User
			if err := s.DB.First(&initial, actor.UserID).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := s.SQL.ExecContext(ctx, "UPDATE users SET preferences_json=NULL,isNewsletterOnly=1,password='',firstname='',lastname='',email_verified_at=NULL WHERE user_id=?", actor.UserID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SQL.ExecContext(ctx, "INSERT INTO newsletter_subscriptions(user_id,email_key,status,locale,consent_version,source,requested_unix) SELECT user_id,email_key,'pending','en','newsletter-v1','/blog/',1000 FROM users WHERE user_id=?", actor.UserID); err != nil {
				t.Fatal(err)
			}
			if err := j.BackfillNewsletterIdentities(ctx, newsletterIdentityFixtureKey(t, 0)); err != nil {
				t.Fatal(err)
			}
			if err := s.NewsletterTransaction(ctx, j, func(tx *gorm.DB) error {
				TrackNewsletterIdentity(tx, actor.UserID)
				return tx.Exec("UPDATE users SET isNewsletterOnly=0, password=?,firstname=?,lastname=?,email_verified_at=1001 WHERE user_id=?", initial.Password, initial.FirstName, initial.LastName, actor.UserID).Error
			}); err != nil {
				t.Fatal("promotion", err)
			}
			if err := j.ValidateNewsletterIdentities(ctx); err != nil {
				t.Fatal(err)
			}
			rec, found, err := j.NewsletterIdentity(ctx, actor.UserID)
			if err != nil || !found || rec.Class != "app" || len(rec.OwnershipEpoch) != 32 {
				t.Fatal("missing bound app identity", err)
			}
			if stage == "epoch" {
				if _, err := s.SQL.ExecContext(ctx, "UPDATE users SET newsletter_ownership_epoch=? WHERE user_id=?", strings.Repeat("c", 32), actor.UserID); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "class" {
				if _, err := j.store.SQL.ExecContext(ctx, "UPDATE newsletter_identity_registry SET class='contact',address_tag=?,key_version=1,ownership_epoch=NULL WHERE user_id=?", strings.Repeat("e", 64), actor.UserID); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "decision" {
				if _, err := s.SQL.ExecContext(ctx, "UPDATE newsletter_subscriptions SET revision=revision+1 WHERE user_id=?", actor.UserID); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "incarnation" {
				if _, err := j.store.SQL.ExecContext(ctx, "UPDATE newsletter_identity_registry SET incarnation=? WHERE user_id=?", strings.Repeat("5", 32), actor.UserID); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "missing" {
				if _, err := j.store.SQL.ExecContext(ctx, "DELETE FROM newsletter_identity_registry WHERE user_id=?", actor.UserID); err != nil {
					t.Fatal(err)
				}
			}
			op := strings.Repeat("d", 32)
			_, err = j.DeleteAccount(ctx, actor, op, "DELETE", time.Now(), AccountDeletionOptions{})
			var accounts, subscriptions, proofs int
			if q := s.SQL.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM users WHERE user_id=?),(SELECT count(*) FROM newsletter_subscriptions WHERE user_id=?),(SELECT count(*) FROM lifecycle_operations WHERE operation=?)", actor.UserID, actor.UserID, op).Scan(&accounts, &subscriptions, &proofs); q != nil {
				t.Fatal(q)
			}
			if stage == "original" {
				if err != nil || accounts != 0 || subscriptions != 0 || proofs != 1 {
					t.Fatal("ordinary bound deletion failed", accounts, subscriptions, proofs, err)
				}
			} else if err == nil || accounts != 1 || subscriptions != 1 || proofs != 0 {
				t.Fatal("ownership disagreement allowed deletion or changed records", accounts, subscriptions, proofs, err)
			}
		})
	}
}

func TestBoundAccountRefusesUnjournalledSubscription(t *testing.T) {
	s, j, actor := accountDeletionFixture(t)
	ctx := t.Context()
	if err := j.BackfillNewsletterIdentities(ctx, newsletterIdentityFixtureKey(t, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SQL.ExecContext(ctx, "INSERT INTO newsletter_subscriptions(user_id,email_key,status,locale,consent_version,source,requested_unix) SELECT user_id,email_key,'pending','en','newsletter-v1','/blog/',1000 FROM users WHERE user_id=?", actor.UserID); err != nil {
		t.Fatal(err)
	}
	op := strings.Repeat("9", 32)
	_, err := j.DeleteAccount(ctx, actor, op, "DELETE", time.Now(), AccountDeletionOptions{})
	var members, decisions, receipts int
	if q := s.SQL.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM users WHERE user_id=?),(SELECT count(*) FROM newsletter_subscriptions WHERE user_id=?),(SELECT count(*) FROM lifecycle_operations WHERE operation=?)", actor.UserID, actor.UserID, op).Scan(&members, &decisions, &receipts); q != nil {
		t.Fatal(q)
	}
	if err == nil || members != 1 || decisions != 1 || receipts != 0 {
		t.Fatal("unresolved subscription permitted erasure", members, decisions, receipts, err)
	}
}

func TestBoundAccountContactRetiresWithItsOwnAuthority(t *testing.T) {
	s, j, actor := newsletterContactFixture(t)
	ctx := t.Context()
	if _, err := s.SQL.ExecContext(ctx, "INSERT INTO newsletter_subscriptions(user_id,email_key,status,locale,consent_version,source,requested_unix) SELECT user_id,email_key,'pending','en','newsletter-v1','/blog/',1000 FROM users WHERE user_id=?", actor.UserID); err != nil {
		t.Fatal(err)
	}
	rateKey := bytes.Repeat([]byte{8}, 32)
	key, err := DeriveNewsletterIdentityKey(rateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.BackfillNewsletterIdentities(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := j.CleanupNewsletterFiles(ctx); err != nil {
		t.Fatal("initial cleanup", err)
	}
	if err := j.ValidateNewsletterIdentities(ctx); err != nil {
		t.Fatal("initial validation", err)
	}
	if _, err := j.EraseNewsletterContact(ctx, actor, rateKey, time.Now(), AccountDeletionOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := j.ValidateNewsletterIdentities(ctx); err != nil {
		t.Fatal(err)
	}
}
