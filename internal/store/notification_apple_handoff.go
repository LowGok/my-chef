package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"gorm.io/gorm"
)

const appleReminderHandoffTTL = 15 * time.Minute

// appleReminderHandoff is a server-side permit. Its issuer must authenticate
// the source installation and the current signed destination before constructing
// it. It is not a request payload. The source seal pins one encrypted row.
type appleReminderHandoff struct {
	sourceFamily        string
	sourceSeal          [sha256.Size]byte
	sourceRevision      int64
	destinationFamily   string
	destinationLane     string
	destinationRevision int64
	incarnation         string
	challenge           [32]byte
	deadline            time.Time
	attempt             string
}

// moveAppleReminderEnrollment opens one pinned source row only after identifying
// the same account in the destination. Source retirement and insertion share
// one transaction. Replays cannot move a new enrollment even after rollback.
func (s *ReminderSettings) moveAppleReminderEnrollment(ctx context.Context, actor PersonalActor, permit appleReminderHandoff, proof []byte) error {
	return s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.moveAppleReminderEnrollmentIn(ctx, tx, actor, permit, proof, s.now())
	})
}

func (s *ReminderSettings) moveAppleReminderEnrollmentIn(ctx context.Context, tx *gorm.DB, actor PersonalActor, permit appleReminderHandoff, proof []byte, at time.Time) error {
	if !actor.Native || !validPersonalID(permit.sourceFamily) || !validPersonalID(permit.destinationFamily) ||
		permit.sourceFamily == permit.destinationFamily || permit.challenge == [32]byte{} || len(proof) != sha256.Size ||
		permit.sourceRevision <= 0 || permit.destinationRevision <= 0 {
		return ErrReminderPermission
	}
	var sourceLane string
	switch permit.destinationLane {
	case PublicNativeLane:
		sourceLane = "app"
	case "app":
		sourceLane = PublicNativeLane
	default:
		return ErrReminderPermission
	}
	if !s.identityProviderEnabled(sourceLane, "production", "apns") ||
		!s.identityProviderEnabled(permit.destinationLane, "production", "apns") {
		return ErrReminderPermission
	}
	if !permit.deadline.After(at) || permit.deadline.After(at.Add(appleReminderHandoffTTL)) {
		return ErrReminderPermission
	}
	owner, err := personalAuthority(tx, actor, at)
	if err != nil {
		return err
	}
	if owner != permit.incarnation {
		return ErrReminderPermission
	}
	if err := reminderFamily(tx, actor, permit.destinationFamily, "ios", at); err != nil {
		return err
	}
	public, err := reminderPreferenceScope(ctx, tx, actor)
	if err != nil {
		return err
	}
	if public != (permit.destinationLane == PublicNativeLane) {
		return ErrReminderPermission
	}
	var destination bool
	err = tx.Raw(`SELECT EXISTS(SELECT 1 FROM native_families f WHERE f.id=?
AND f.identity_lane=? AND f.identity_revision=? AND `+reminderFamilyPolicy+`
AND NOT EXISTS(SELECT 1 FROM reminder_installations WHERE family_id=f.id))`,
		permit.destinationFamily, permit.destinationLane, permit.destinationRevision).Row().Scan(&destination)
	if err != nil {
		return err
	}
	if !destination {
		return ErrReminderPermission
	}
	if err := s.reminderEnrollmentOptedIn(ctx, tx, actor.UserID, owner, public, at); err != nil {
		return err
	}

	tag, cipher, err := appleReminderSource(tx, permit.sourceFamily, sourceLane, permit.sourceRevision, owner, at)
	if err != nil {
		return err
	}
	if sha256.Sum256(cipher) != permit.sourceSeal {
		return ErrReminderPermission
	}
	token, err := s.vault.Open(nil, nil, cipher, []byte(owner+":"+permit.sourceFamily+":apns"))
	if err != nil {
		return ErrReminderPermission
	}
	defer clear(token)
	if !apnsTokenShape.Match(token) {
		return ErrReminderPermission
	}
	raw := make([]byte, hex.DecodedLen(len(token)))
	defer clear(raw)
	if _, err := hex.Decode(raw, token); err != nil {
		return ErrReminderPermission
	}
	mac := hmac.New(sha256.New, raw)
	_, _ = mac.Write([]byte("mychef-apns-handoff-v1\x00" + permit.destinationFamily + "\x00"))
	_, _ = mac.Write(permit.challenge[:])
	if !hmac.Equal(mac.Sum(nil), proof) {
		return ErrReminderPermission
	}
	callbackTag := s.appleCallbackTag(appleCallbackDigestRaw(raw))
	if err := appleRegistrationAvailable(tx, permit.destinationFamily, callbackTag, at); err != nil {
		return err
	}
	retired := tx.Exec("DELETE FROM reminder_installations WHERE family_id=? AND token_cipher=?", permit.sourceFamily, cipher)
	if retired.Error != nil {
		return retired.Error
	}
	if retired.RowsAffected != 1 {
		return ErrReminderPermission
	}
	enrolled := s.vault.Seal(nil, nil, token, []byte(owner+":"+permit.destinationFamily+":apns"))
	return tx.Exec(`INSERT INTO reminder_installations
(family_id,incarnation,platform,provider,token_tag,token_cipher,refreshed_unix,identity_lane,environment,identity_revision,apple_callback_tag,apple_handoff_attempt)
VALUES(?,?,'ios','apns',?,?,?,?,'production',?,?,nullif(?,''))`,
		permit.destinationFamily, owner, tag, enrolled, at.Unix(), permit.destinationLane, permit.destinationRevision, callbackTag, permit.attempt).Error
}

func appleReminderSource(tx *gorm.DB, family, lane string, revision int64, owner string, at time.Time) (tag, cipher []byte, err error) {
	err = tx.Raw(`SELECT i.token_tag,i.token_cipher`+reminderFamilyActive+`
AND i.family_id=? AND i.identity_lane=? AND i.identity_revision=?
AND i.platform='ios' AND i.provider='apns' AND i.environment='production'`,
		owner, at.Unix(), at.Unix(), at.Add(-reminderRegistrationMaxAge).Unix(), family, lane, revision).Row().Scan(&tag, &cipher)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrReminderPermission
	}
	return tag, cipher, err
}
