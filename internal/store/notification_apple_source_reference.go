package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
)

type appleReminderWithdrawals struct {
	Preference int64 `json:"p"`
	Device     int64 `json:"d"`
}

func readAppleReminderWithdrawals(tx *gorm.DB, owner, family, lane string) (appleReminderWithdrawals, error) {
	var value appleReminderWithdrawals
	err := tx.Raw(`SELECT apple_withdrawal_revision,coalesce((SELECT revision FROM reminder_apple_device_withdrawals WHERE family_id=?),0)
FROM reminder_preferences WHERE incarnation=? AND public_app=?`, family, owner, lane == PublicNativeLane).
		Row().Scan(&value.Preference, &value.Device)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrReminderPermission
	}
	return value, err
}

type appleReminderSourceReference struct {
	Family      string                   `json:"f"`
	Lane        string                   `json:"l"`
	Revision    int64                    `json:"r"`
	Seal        []byte                   `json:"s"`
	Attempt     string                   `json:"a,omitempty"`
	Withdrawals appleReminderWithdrawals `json:"w"`
}

func appleReminderSourceReferenceBinding(owner string, device [32]byte) []byte {
	return append([]byte("mychef-apns-source-reference-v1\x00"+owner+"\x00"), device[:]...)
}

func (s *ReminderSettings) sealAppleReminderSourceReference(endpoint appleReminderEndpoint, a appleReminderAuthority, seal []byte, attempt string, withdrawals appleReminderWithdrawals) (string, error) {
	value, err := json.Marshal(appleReminderSourceReference{
		Family: a.family, Lane: endpoint.lane, Revision: endpoint.revision, Seal: seal, Attempt: attempt, Withdrawals: withdrawals,
	})
	if err != nil {
		return "", err
	}
	defer clear(value)
	return base64.StdEncoding.EncodeToString(s.vault.Seal(nil, nil, value, appleReminderSourceReferenceBinding(endpoint.owner, a.device))), nil
}

func (s *ReminderSettings) openAppleReminderSourceReference(owner string, device [32]byte, reference string) (appleReminderSourceReference, error) {
	var source appleReminderSourceReference
	protected, err := appleReminderDecode(reference, 512)
	if err != nil {
		return source, err
	}
	defer clear(protected)
	value, err := s.vault.Open(nil, nil, protected, appleReminderSourceReferenceBinding(owner, device))
	if err != nil {
		return source, ErrReminderPermission
	}
	defer clear(value)
	if json.Unmarshal(value, &source) != nil || !validPersonalID(source.Family) || source.Revision <= 0 ||
		(source.Lane != "app" && source.Lane != PublicNativeLane) {
		return source, ErrReminderPermission
	}
	if (source.Attempt == "" && len(source.Seal) != sha256.Size) ||
		(source.Attempt != "" && (!validPersonalID(source.Attempt) || len(source.Seal) != 0)) {
		return source, ErrReminderPermission
	}
	return source, nil
}

func (s *ReminderSettings) appleReminderReferenceRecord(ctx context.Context, tx *gorm.DB, a appleReminderAuthority, endpoint appleReminderEndpoint, source appleReminderSourceReference, at time.Time) (appleReminderRecord, error) {
	candidate := appleReminderRecord{
		Incarnation: endpoint.owner, SourceFamily: source.Family, SourceLane: source.Lane, SourceRevision: source.Revision,
		SourceSeal: source.Seal, Device: a.device[:], SourcePreferenceWithdrawal: source.Withdrawals.Preference,
		SourceDeviceWithdrawal: source.Withdrawals.Device,
	}
	if source.Attempt != "" {
		// This reference has no authority until its exact transfer wrote the
		// current installation. The same callback on a different row is insufficient.
		var cipher []byte
		err := tx.Raw(`SELECT token_cipher FROM reminder_installations WHERE family_id=? AND apple_handoff_attempt=?`,
			source.Family, source.Attempt).Row().Scan(&cipher)
		if errors.Is(err, sql.ErrNoRows) {
			return candidate, ErrReminderPermission
		}
		if err != nil {
			return candidate, err
		}
		seal := sha256.Sum256(cipher)
		candidate.SourceSeal = seal[:]
	}
	if err := s.verifyAppleReminderHandoffSource(ctx, tx, candidate, a.actor.UserID, at); err != nil {
		return candidate, err
	}
	return candidate, nil
}

func (s *ReminderSettings) appleReminderSourceByReference(ctx context.Context, tx *gorm.DB, a appleReminderAuthority, to appleReminderEndpoint, reference string, at time.Time) (appleReminderRecord, error) {
	var record appleReminderRecord
	source, err := s.openAppleReminderSourceReference(to.owner, a.device, reference)
	if err != nil {
		return record, err
	}
	if source.Family == a.family || source.Lane == to.lane {
		return record, ErrReminderPermission
	}
	candidate, err := s.appleReminderReferenceRecord(ctx, tx, a, to, source, at)
	if err != nil {
		return record, err
	}
	// A live attempt always governs retries. Expiry is the only way this
	// reference may replace it, regardless of which request reaches us first.
	record, err = readAppleReminderRecord(tx.Raw(appleReminderRecordSQL+" WHERE source_family=? AND expires_unix>?",
		source.Family, at.Unix()))
	if err == nil {
		if !record.sameSource(candidate) {
			return appleReminderRecord{}, ErrReminderPermission
		}
		return record, nil
	}
	if !errors.Is(err, ErrReminderPermission) {
		return record, err
	}
	var hash [32]byte
	if _, err := rand.Read(hash[:]); err != nil {
		return record, err
	}
	candidate.ExpiresUnix = at.Add(appleReminderHandoffTTL).Unix()
	result := tx.Exec(`INSERT INTO reminder_apple_handoffs
(source_family,source_lane,source_revision,incarnation,source_seal,device,ticket_hash,expires_unix,source_preference_withdrawal,source_device_withdrawal)
VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(source_family) DO UPDATE SET
source_lane=excluded.source_lane,source_revision=excluded.source_revision,incarnation=excluded.incarnation,
source_seal=excluded.source_seal,device=excluded.device,ticket_hash=excluded.ticket_hash,expires_unix=excluded.expires_unix,
source_preference_withdrawal=excluded.source_preference_withdrawal,source_device_withdrawal=excluded.source_device_withdrawal,
attempt=NULL,challenge=NULL,destination_family=NULL,destination_revision=NULL,destination_build=NULL
WHERE expires_unix<=?`, candidate.SourceFamily, candidate.SourceLane, candidate.SourceRevision, candidate.Incarnation,
		candidate.SourceSeal, candidate.Device, hash[:], candidate.ExpiresUnix, candidate.SourcePreferenceWithdrawal, candidate.SourceDeviceWithdrawal, at.Unix())
	if result.Error != nil {
		return record, result.Error
	}
	if result.RowsAffected != 1 {
		return record, ErrReminderPermission
	}
	return candidate, nil
}

// Returning to the original build before a transfer commits keeps that
// enrollment active. Retire only the exact pending attempt under the same
// writer before telling the client it is safe to forget the pending state.
func (s *ReminderSettings) cancelAppleReminderTransfer(ctx context.Context, a appleReminderAuthority, attempt, reference, destinationReference string) (bool, error) {
	var sameFamily bool
	err := s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		current, err := s.appleReminderEndpoint(ctx, tx, a, at)
		if err != nil {
			return err
		}
		if err := verifyAppleReminderConsent(tx, current, a); err != nil {
			return err
		}
		source, err := s.openAppleReminderSourceReference(current.owner, a.device, reference)
		if err != nil {
			return err
		}
		if source.Lane != current.lane || source.Revision != current.revision {
			return ErrReminderPermission
		}
		candidate, err := s.appleReminderReferenceRecord(ctx, tx, a, current, source, at)
		if errors.Is(err, ErrReminderPermission) {
			return s.settleClosedAppleReminderSource(tx, current, a, source, attempt, destinationReference, at)
		}
		if err != nil {
			return err
		}
		sameFamily = source.Family == a.family
		record, err := readAppleReminderRecord(tx.Raw(appleReminderRecordSQL+" WHERE source_family=?", source.Family))
		if errors.Is(err, ErrReminderPermission) {
			return nil
		}
		if err != nil {
			return err
		}
		if record.Attempt != attempt || !record.sameSource(candidate) {
			return ErrReminderPermission
		}
		// Remove the exact row even after expiry so clock rollback cannot
		// revive an attempt the original installation has abandoned.
		result := tx.Exec("DELETE FROM reminder_apple_handoffs WHERE source_family=? AND attempt=?", source.Family, attempt)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrReminderPermission
		}
		return tx.Exec(`UPDATE reminder_apple_handoff_outcomes SET state='cancelled'
WHERE destination_family=? AND attempt=? AND state='pending'`, record.DestinationFamily, attempt).Error
	})
	return sameFamily, err
}
