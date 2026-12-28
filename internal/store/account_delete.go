package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"gorm.io/gorm"
)

var (
	ErrAccountConfirmation = errors.New("type DELETE to confirm account deletion")
	ErrAccountDeletion     = errors.New("account deletion unavailable")
)

type AccountDeletion struct{ Operation string }
type AccountDeletionOptions struct {
	// Hooks join the same database transaction. No provider request is made here.
	Cleanup     func(*gorm.DB, User) error
	Capture     func(*gorm.DB, User, string) error
	FinalNotice func(*gorm.DB, User, string) error
	AfterDelete func(*gorm.DB, User) error
	Fault       func(string) error
}

func randomLifecycleID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", ErrAccountDeletion
	}
	return hex.EncodeToString(id[:]), nil
}
func deletionFault(opts AccountDeletionOptions, stage string) error {
	if opts.Fault != nil {
		return opts.Fault(stage)
	}
	return nil
}

func (j *LifecycleJournal) captureAsset(ctx context.Context, incarnation, kind, target, provider string) error {
	var existing LifecycleWork
	err := j.store.DB.WithContext(ctx).Where("kind=? AND target=? AND provider=?", kind, target, provider).Take(&existing).Error
	if err == nil {
		if existing.Incarnation != incarnation {
			return nil
		}
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrLifecycleJournal
	}
	id, err := randomLifecycleID()
	if err != nil {
		return err
	}
	return j.reserveLifecycleWork(ctx, LifecycleWork{ID: id, Incarnation: incarnation, Kind: kind, Target: target, Provider: provider, State: "live", StartedNS: 1, Finished: true, Confirmed: true}, true)
}
func (j *LifecycleJournal) captureStoredAssets(ctx context.Context, tx *gorm.DB, user int64, incarnation string) error {
	var targets []struct {
		Target   string
		ImageURL *string
	}
	if err := tx.Raw(`SELECT DISTINCT cloudinary_public_id AS target,recipeimg AS image_url FROM meals m WHERE creator_id=? AND cloudinary_public_id IS NOT NULL AND cloudinary_public_id!=''`, user).Scan(&targets).Error; err != nil {
		return err
	}
	for _, target := range targets {
		if err := j.captureAsset(ctx, incarnation, "image", target.Target, assetURLBinding(target.ImageURL)); err != nil {
			return err
		}
	}
	return j.capturePersonalAssets(ctx, tx, user, incarnation)
}

func purgeAccountRows(tx *gorm.DB, user int64, incarnation string, opts AccountDeletionOptions) error {
	if err := tx.Exec("DELETE FROM personal_photo_limits WHERE key=?", "account:"+incarnation).Error; err != nil {
		return err
	}
	if err := tx.Exec("DELETE FROM signup_proofs WHERE id IN(SELECT proof_id FROM account_signup_owners WHERE incarnation=?)", incarnation).Error; err != nil {
		return err
	}
	// Feedback has deliberate non-cascading foreign keys. Link its notice before
	// removing the report, then remove only that account's attributable mail.
	if err := tx.Exec(`INSERT OR IGNORE INTO account_mail_owners SELECT r.outbox_id,? FROM feedback_reports r WHERE r.user_id=?`, incarnation, user).Error; err != nil {
		return err
	}
	for _, table := range []string{"feedback_reports", "feedback_ratings", "feedback_rating_receipts"} {
		if err := tx.Exec("DELETE FROM "+table+" WHERE user_id=?", user).Error; err != nil {
			return err
		}
	}
	if err := deletionFault(opts, "feedback"); err != nil {
		return err
	}
	if err := tx.Exec(`DELETE FROM email_events WHERE provider_id IN(SELECT provider_id FROM email_outbox WHERE id IN(SELECT outbox_id FROM account_mail_owners WHERE incarnation=?))`, incarnation).Error; err != nil {
		return err
	}
	if err := tx.Exec(`DELETE FROM email_outbox WHERE id IN(SELECT outbox_id FROM account_mail_owners WHERE incarnation=?)`, incarnation).Error; err != nil {
		return err
	}
	return deletionFault(opts, "mail")
}

// DeleteAccount serializes against email dispatch, commits the purge and its
// SQLite proof together, then durably commits the independent marker. An
// uncertain commit never returns success or cancels a potentially committed purge.
func (j *LifecycleJournal) DeleteAccount(ctx context.Context, actor AccountActor, operation, confirmation string, now time.Time, opts AccountDeletionOptions) (AccountDeletion, error) {
	if confirmation != "DELETE" || !opaqueLifecycleID(operation) {
		return AccountDeletion{}, ErrAccountConfirmation
	}
	result, err := j.deleteAccount(ctx, actor.UserID, operation, now, opts, func(tx *gorm.DB) error { return accountAuthority(tx, actor, now) })
	if err == nil && j.app.newsletterJournalRequired.Load() {
		err = j.CleanupNewsletterFiles(ctx)
	}
	return result, err
}

func (j *LifecycleJournal) deleteAccount(ctx context.Context, userID int64, operation string, now time.Time, opts AccountDeletionOptions, authorize func(*gorm.DB) error) (AccountDeletion, error) {
	j.app.AccountWork.Lock()
	defer j.app.AccountWork.Unlock()
	if err := j.CheckReady(ctx); err != nil {
		return AccountDeletion{}, err
	}
	if j.app.Analytics != nil {
		var result AccountDeletion
		err := j.app.Analytics.WithDeletionFence(ctx, func(revoke func(string) error) error {
			old := opts.Capture
			opts.Capture = func(tx *gorm.DB, u User, inc string) error {
				if err := revoke(inc); err != nil {
					return err
				}
				if old != nil {
					return old(tx, u, inc)
				}
				return nil
			}
			var err error
			result, err = j.deleteAccountLocked(ctx, userID, operation, now, opts, authorize)
			return err
		})
		return result, err
	}
	if j.app.analyticsRequired(ctx) {
		return AccountDeletion{}, ErrAccountDeletion
	}
	return j.deleteAccountLocked(ctx, userID, operation, now, opts, authorize)
}

// A namespace can be bound even though an app-only customer has never
// subscribed. Decide whether retirement is required while the owner and
// consent rows are still present. Only the journal uses another connection.
func (j *LifecycleJournal) trackDeletionIdentity(ctx context.Context, tx *gorm.DB, user User, incarnation string) error {
	if !j.app.newsletterJournalRequired.Load() {
		return nil
	}
	record, found, err := readNewsletterIdentity(j.store.DB.WithContext(ctx), user.ID)
	if err != nil {
		return err
	}
	if found {
		if err := j.validateNewsletterIdentityPostState(ctx, tx, record); err != nil {
			return err
		}
		TrackNewsletterIdentity(tx, user.ID)
		return nil
	}
	if user.IsNewsletterOnly || user.NewsletterOwnershipEpoch != nil || user.NewsletterMinimised {
		return ErrLifecycleUncertain
	}
	var history bool
	err = tx.Raw(`SELECT EXISTS(SELECT 1 FROM newsletter_subscriptions WHERE user_id = ?)
        OR EXISTS(SELECT 1 FROM newsletter_proofs WHERE user_id = ?)
        OR EXISTS(SELECT 1 FROM newsletter_identity_matches WHERE user_id = ?)
        OR EXISTS(SELECT 1 FROM newsletter_identity_commits
                  WHERE user_id = ? AND incarnation = ? AND disposition = 'committed')`,
		user.ID, user.ID, user.ID, user.ID, incarnation).Row().Scan(&history)
	if err != nil || history {
		return ErrLifecycleUncertain
	}
	return nil
}

func (j *LifecycleJournal) deleteAccountLocked(ctx context.Context, userID int64, operation string, now time.Time, opts AccountDeletionOptions, authorize func(*gorm.DB) error) (AccountDeletion, error) {
	if j.app.newsletterJournalRequired.Load() {
		ctx = j.app.newsletterTransactionContext(ctx)
	}
	tx := j.app.DB.WithContext(ctx).Begin()
	if tx.Error != nil {
		return AccountDeletion{}, ErrAccountDeletion
	}
	defer func() { _ = tx.Rollback().Error }()
	if err := authorize(tx); err != nil {
		return AccountDeletion{}, err
	}
	var user User
	if err := tx.First(&user, userID).Error; err != nil {
		return AccountDeletion{}, ErrAccountAccess
	}
	var incarnation string
	if err := tx.Raw("SELECT incarnation FROM account_incarnations WHERE user_id=?", user.ID).Row().Scan(&incarnation); err != nil {
		return AccountDeletion{}, ErrAccountDeletion
	}
	if err := j.trackDeletionIdentity(ctx, tx, user, incarnation); err != nil {
		return AccountDeletion{}, err
	}
	if err := j.captureStoredAssets(ctx, tx, user.ID, incarnation); err != nil {
		return AccountDeletion{}, ErrAccountDeletion
	}
	if opts.Capture != nil {
		if err := opts.Capture(tx, user, incarnation); err != nil {
			return AccountDeletion{}, ErrAccountDeletion
		}
	}
	if err := j.PrepareDeletion(ctx, operation, incarnation); err != nil {
		return AccountDeletion{}, err
	}
	// Cancellation must run after rollback and survive an HTTP client disconnect.
	committed := false
	commitAttempted := false
	var identityIntents []NewsletterIdentityIntent
	defer func() {
		if !committed && !commitAttempted {
			_ = tx.Rollback().Error
			repair, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = j.CancelDeletion(repair, operation)
			_ = j.cancelNewsletterTransaction(repair, identityIntents)
		}
	}()
	if err := deletionFault(opts, "prepared"); err != nil {
		return AccountDeletion{}, ErrAccountDeletion
	}
	if opts.Cleanup != nil {
		if err := opts.Cleanup(tx, user); err != nil {
			return AccountDeletion{}, ErrAccountDeletion
		}
	}
	if err := purgeAccountRows(tx, user.ID, incarnation, opts); err != nil {
		return AccountDeletion{}, ErrAccountDeletion
	}
	notice := "skipped"
	if user.EmailVerifiedAt != nil && opts.FinalNotice != nil {
		if err := opts.FinalNotice(tx, user, operation); err != nil {
			return AccountDeletion{}, ErrAccountDeletion
		}
		notice = "queued"
	}
	if err := deletionFault(opts, "notice"); err != nil {
		return AccountDeletion{}, ErrAccountDeletion
	}
	result := tx.Where("user_id=?", user.ID).Delete(&User{})
	if result.Error != nil || result.RowsAffected != 1 {
		return AccountDeletion{}, ErrAccountDeletion
	}
	if err := deletionFault(opts, "user"); err != nil {
		return AccountDeletion{}, ErrAccountDeletion
	}
	if opts.AfterDelete != nil {
		if err := opts.AfterDelete(tx, user); err != nil {
			return AccountDeletion{}, err
		}
	}
	if err := tx.Exec("INSERT INTO lifecycle_operations(operation,incarnation,created_ns,notice) VALUES(?,?,?,?)", operation, incarnation, now.UnixNano(), notice).Error; err != nil {
		return AccountDeletion{}, ErrAccountDeletion
	}
	if err := deletionFault(opts, "proof"); err != nil {
		return AccountDeletion{}, ErrAccountDeletion
	}
	var identityErr error
	identityIntents, identityErr = j.prepareNewsletterTransaction(ctx, tx, operation)
	if identityErr != nil {
		return AccountDeletion{}, identityErr
	}
	commitAttempted = true
	if err := tx.Commit().Error; err != nil {
		return AccountDeletion{}, ErrLifecycleUncertain
	}
	committed = true
	j.CancelAccountWork(incarnation)
	if err := deletionFault(opts, "sqlite"); err != nil {
		return AccountDeletion{}, ErrLifecycleUncertain
	}
	repair, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := j.CommitDeletion(repair, operation); err != nil {
		return AccountDeletion{}, ErrLifecycleUncertain
	}
	if err := j.finishNewsletterTransaction(repair, identityIntents); err != nil {
		return AccountDeletion{}, ErrLifecycleUncertain
	}
	if err := deletionFault(opts, "marker"); err != nil {
		return AccountDeletion{}, ErrLifecycleUncertain
	}
	return AccountDeletion{Operation: operation}, nil
}
