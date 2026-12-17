package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
)

func appleReminderOriginDigest(source appleReminderSourceReference) ([]byte, error) {
	raw, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	return digest[:], nil
}

func (s *ReminderSettings) recordAppleReminderPendingOutcome(tx *gorm.DB, record appleReminderRecord, destination string, at time.Time) error {
	original := appleReminderSourceReference{
		Family: record.SourceFamily, Lane: record.SourceLane, Revision: record.SourceRevision, Seal: record.SourceSeal,
		Withdrawals: appleReminderWithdrawals{Preference: record.SourcePreferenceWithdrawal, Device: record.SourceDeviceWithdrawal},
	}
	origin, err := appleReminderOriginDigest(original)
	if err != nil {
		return err
	}
	var priorAttempt string
	if err := tx.Raw("SELECT coalesce(apple_handoff_attempt,'') FROM reminder_installations WHERE family_id=?",
		record.SourceFamily).Row().Scan(&priorAttempt); err != nil {
		return err
	}
	var alternate []byte
	if priorAttempt != "" {
		original.Seal, original.Attempt = nil, priorAttempt
		alternate, err = appleReminderOriginDigest(original)
		if err != nil {
			return err
		}
	}
	result := tx.Exec(`INSERT INTO reminder_apple_handoff_outcomes(destination_family,attempt,origin,alternate_origin,state)
VALUES(?,?,?,?,'pending') ON CONFLICT(destination_family) DO UPDATE SET
attempt=excluded.attempt,origin=excluded.origin,alternate_origin=excluded.alternate_origin,state=excluded.state
WHERE reminder_apple_handoff_outcomes.state<>'pending' OR NOT EXISTS(
 SELECT 1 FROM reminder_apple_handoffs h WHERE h.attempt=reminder_apple_handoff_outcomes.attempt AND h.expires_unix>?
)`, destination, record.Attempt, origin, alternate, at.Unix())
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrReminderPermission
	}
	return nil
}

// Revocation or withdrawal can close an attempt even after its lease row
// has been pruned. Require the exact destination witness before confirming
// that no prior transfer committed.
func (s *ReminderSettings) settleClosedAppleReminderSource(tx *gorm.DB, current appleReminderEndpoint, a appleReminderAuthority,
	source appleReminderSourceReference, attempt, destinationReference string, at time.Time) error {
	if destinationReference == "" {
		return ErrReminderPermission
	}
	destination, err := s.openAppleReminderSourceReference(current.owner, a.device, destinationReference)
	if err != nil {
		return err
	}
	if destination.Attempt != attempt || destination.Lane == source.Lane || destination.Family == source.Family {
		return ErrReminderPermission
	}
	origin, err := appleReminderOriginDigest(source)
	if err != nil {
		return err
	}
	withdrawals, err := readAppleReminderWithdrawals(tx, current.owner, source.Family, source.Lane)
	if err != nil {
		return err
	}
	withdrawn := withdrawals.Preference > source.Withdrawals.Preference || withdrawals.Device > source.Withdrawals.Device
	result := tx.Exec(`UPDATE reminder_apple_handoff_outcomes SET state='cancelled'
WHERE destination_family=? AND attempt=? AND (origin=? OR alternate_origin=?) AND state IN ('pending','cancelled')
AND (state='cancelled' OR ? OR NOT EXISTS(SELECT 1 FROM native_families WHERE id=?))
AND NOT EXISTS(SELECT 1 FROM reminder_apple_handoffs WHERE attempt=?)
AND EXISTS(SELECT 1 FROM native_families f JOIN sessions a ON a.hash=f.anchor_hash
JOIN account_incarnations i ON i.user_id=a.user_id WHERE f.id=reminder_apple_handoff_outcomes.destination_family
AND i.incarnation=? AND f.identity_lane=? AND f.identity_revision=? AND f.platform='ios'
AND f.expires_unix>? AND a.expires_unix>? AND `+reminderFamilyPolicy+")",
		destination.Family, attempt, origin, origin, withdrawn, source.Family, attempt, current.owner, destination.Lane,
		destination.Revision, at.Unix(), at.Unix())
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrReminderPermission
	}
	return nil
}

func requireAppleReminderPendingOutcome(tx *gorm.DB, destination, attempt string) error {
	var state string
	err := tx.Raw("SELECT state FROM reminder_apple_handoff_outcomes WHERE destination_family=? AND attempt=?", destination, attempt).
		Row().Scan(&state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && state != "pending") {
		return ErrReminderPermission
	}
	return err
}
