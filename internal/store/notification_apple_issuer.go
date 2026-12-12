package store

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

// The native authorization boundary constructs this value after checking the
// signed build and a fresh device assertion. Neither digest is caller metadata.
type appleReminderAuthority struct {
	actor   PersonalActor
	family  string
	lane    string
	device  [sha256.Size]byte
	build   [sha256.Size]byte
	consent appleReminderConsent
}

type appleReminderChallenge struct {
	Attempt              string `json:"attempt"`
	DestinationLane      string `json:"destinationLane"`
	DestinationFamily    string `json:"destinationFamily"`
	Challenge            string `json:"challenge"`
	ExpiresAt            int64  `json:"expiresAt"`
	ServerTime           int64  `json:"serverTime"`
	RecoveryProof        string `json:"recoveryProof"`
	Supersedes           string `json:"supersedes,omitempty"`
	DestinationReference string `json:"destinationReference"`
}

type appleReminderPreparation struct {
	Ticket          string `json:"ticket"`
	SourceReference string `json:"sourceReference"`
}

type appleReminderEndpoint struct {
	owner    string
	lane     string
	revision int64
}

func (s *ReminderSettings) appleReminderEndpoint(ctx context.Context, tx *gorm.DB, a appleReminderAuthority, at time.Time) (appleReminderEndpoint, error) {
	if a.device == [32]byte{} || a.build == [32]byte{} {
		return appleReminderEndpoint{}, ErrReminderPermission
	}
	return s.appleReminderActorEndpoint(ctx, tx, a.actor, a.family, a.lane, at)
}

func (s *ReminderSettings) appleReminderActorEndpoint(ctx context.Context, tx *gorm.DB, actor PersonalActor, family, lane string, at time.Time) (appleReminderEndpoint, error) {
	var endpoint appleReminderEndpoint
	if !actor.Native || !validPersonalID(family) {
		return endpoint, ErrReminderPermission
	}
	var err error
	endpoint.owner, err = personalAuthority(tx, actor, at)
	if err != nil {
		return endpoint, err
	}
	if err := reminderFamily(tx, actor, family, "ios", at); err != nil {
		return endpoint, err
	}
	err = tx.Raw(`SELECT f.identity_lane,f.identity_revision FROM native_families f
WHERE f.id=? AND f.identity_lane IN ('app','public-app') AND `+reminderFamilyPolicy, family).Row().Scan(&endpoint.lane, &endpoint.revision)
	if errors.Is(err, sql.ErrNoRows) {
		return endpoint, ErrReminderPermission
	}
	if err != nil {
		return endpoint, err
	}
	public, err := reminderPreferenceScope(ctx, tx, actor)
	if err != nil {
		return endpoint, err
	}
	if (lane != "" && lane != endpoint.lane) || public != (endpoint.lane == PublicNativeLane) || !s.identityProviderEnabled(endpoint.lane, "production", "apns") {
		return endpoint, ErrReminderPermission
	}
	return endpoint, s.reminderEnrollmentOptedIn(ctx, tx, actor.UserID, endpoint.owner, public, at)
}

func (s *ReminderSettings) prepareAppleReminderHandoff(ctx context.Context, source appleReminderAuthority) (appleReminderPreparation, error) {
	var response appleReminderPreparation
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return response, err
	}
	defer clear(secret[:])
	ticketHash := sha256.Sum256(secret[:])
	err := s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		from, err := s.appleReminderEndpoint(ctx, tx, source, at)
		if err != nil {
			return err
		}
		if err := verifyAppleReminderConsent(tx, from, source); err != nil {
			return err
		}
		_, cipher, err := appleReminderSource(tx, source.family, from.lane, from.revision, from.owner, at)
		if err != nil {
			return err
		}
		seal := sha256.Sum256(cipher)
		withdrawals, err := readAppleReminderWithdrawals(tx, from.owner, source.family, from.lane)
		if err != nil {
			return err
		}
		reference, err := s.sealAppleReminderSourceReference(from, source, seal[:], "", withdrawals)
		if err != nil {
			return err
		}
		result := tx.Exec(`INSERT INTO reminder_apple_handoffs
(source_family,source_lane,source_revision,incarnation,source_seal,device,ticket_hash,expires_unix,source_preference_withdrawal,source_device_withdrawal)
VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(source_family) DO UPDATE SET
source_lane=excluded.source_lane,source_revision=excluded.source_revision,incarnation=excluded.incarnation,
source_seal=excluded.source_seal,device=excluded.device,ticket_hash=excluded.ticket_hash,expires_unix=excluded.expires_unix,
source_preference_withdrawal=excluded.source_preference_withdrawal,source_device_withdrawal=excluded.source_device_withdrawal,
attempt=NULL,challenge=NULL,destination_family=NULL,destination_revision=NULL,destination_build=NULL
WHERE attempt IS NULL OR expires_unix<=? OR source_seal<>excluded.source_seal`,
			source.family, from.lane, from.revision, from.owner, seal[:], source.device[:], ticketHash[:],
			at.Add(appleReminderHandoffTTL).Unix(), withdrawals.Preference, withdrawals.Device, at.Unix())
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrReminderPermission
		}
		response = appleReminderPreparation{Ticket: hex.EncodeToString(secret[:]), SourceReference: reference}
		return nil
	})
	return response, err
}

type appleReminderRecord struct {
	SourceFamily               string
	SourceLane                 string
	SourceRevision             int64
	Incarnation                string
	SourceSeal                 []byte
	SourcePreferenceWithdrawal int64
	SourceDeviceWithdrawal     int64
	Device                     []byte
	ExpiresUnix                int64
	Attempt                    string
	Challenge                  []byte
	DestinationFamily          string
	DestinationRevision        int64
	DestinationBuild           []byte
}

const appleReminderRecordSQL = `SELECT source_family,source_lane,source_revision,incarnation,source_seal,device,expires_unix,
source_preference_withdrawal,source_device_withdrawal,
coalesce(attempt,'') AS attempt,challenge,coalesce(destination_family,'') AS destination_family,
coalesce(destination_revision,0) AS destination_revision,destination_build FROM reminder_apple_handoffs`

func readAppleReminderRecord(query *gorm.DB) (appleReminderRecord, error) {
	var record appleReminderRecord
	result := query.Scan(&record)
	if result.Error != nil {
		return record, result.Error
	}
	if result.RowsAffected != 1 {
		return record, ErrReminderPermission
	}
	return record, nil
}

func (r appleReminderRecord) permits(a appleReminderAuthority, destination appleReminderEndpoint, at time.Time) bool {
	return r.ExpiresUnix > at.Unix() && r.Incarnation == destination.owner && r.SourceLane != destination.lane &&
		bytes.Equal(r.Device, a.device[:]) && (r.Attempt == "" ||
		(r.DestinationFamily == a.family && r.DestinationRevision == destination.revision && bytes.Equal(r.DestinationBuild, a.build[:])))
}

func (r appleReminderRecord) sameSource(other appleReminderRecord) bool {
	return r.SourceFamily == other.SourceFamily && r.SourceLane == other.SourceLane && r.SourceRevision == other.SourceRevision &&
		r.Incarnation == other.Incarnation && bytes.Equal(r.SourceSeal, other.SourceSeal) && bytes.Equal(r.Device, other.Device) &&
		r.SourcePreferenceWithdrawal == other.SourcePreferenceWithdrawal && r.SourceDeviceWithdrawal == other.SourceDeviceWithdrawal
}

func (s *ReminderSettings) verifyAppleReminderHandoffSource(ctx context.Context, tx *gorm.DB, record appleReminderRecord, userID int64, at time.Time) error {
	if !s.identityProviderEnabled(record.SourceLane, "production", "apns") {
		return ErrReminderPermission
	}
	_, cipher, err := appleReminderSource(tx, record.SourceFamily, record.SourceLane, record.SourceRevision, record.Incarnation, at)
	if err != nil {
		return err
	}
	seal := sha256.Sum256(cipher)
	if !bytes.Equal(seal[:], record.SourceSeal) {
		return ErrReminderPermission
	}
	withdrawals, err := readAppleReminderWithdrawals(tx, record.Incarnation, record.SourceFamily, record.SourceLane)
	if err != nil {
		return err
	}
	if withdrawals.Preference != record.SourcePreferenceWithdrawal || withdrawals.Device != record.SourceDeviceWithdrawal {
		return ErrReminderPermission
	}
	return s.reminderEnrollmentOptedIn(ctx, tx, userID, record.Incarnation, record.SourceLane == PublicNativeLane, at)
}

func (s *ReminderSettings) issueAppleReminderHandoff(ctx context.Context, a appleReminderAuthority, input AppleReminderActionInput) (appleReminderChallenge, error) {
	var response appleReminderChallenge
	if (input.SourceReference == "" && !canonicalAppleReminderHex(input.Ticket)) ||
		(input.SourceReference != "" && input.Ticket != "") {
		return response, ErrReminderPermission
	}
	err := s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		to, err := s.appleReminderEndpoint(ctx, tx, a, at)
		if err != nil {
			return err
		}
		if err := verifyAppleReminderConsent(tx, to, a); err != nil {
			return err
		}
		var record appleReminderRecord
		if input.SourceReference == "" {
			secret, _ := hex.DecodeString(input.Ticket)
			ticketHash := sha256.Sum256(secret)
			clear(secret)
			record, err = readAppleReminderRecord(tx.Raw(appleReminderRecordSQL+" WHERE ticket_hash=?", ticketHash[:]))
		} else {
			record, err = s.appleReminderSourceByReference(ctx, tx, a, to, input.SourceReference, at)
		}
		if err != nil {
			return err
		}
		if !record.permits(a, to, at) {
			return ErrReminderPermission
		}
		var occupied bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM reminder_installations WHERE family_id=?)", a.family).Row().Scan(&occupied); err != nil {
			return err
		}
		if occupied {
			return ErrReminderPermission
		}
		if input.SourceReference == "" {
			if err := s.verifyAppleReminderHandoffSource(ctx, tx, record, a.actor.UserID, at); err != nil {
				return err
			}
		}
		var callbackTag []byte
		if err := tx.Raw("SELECT apple_callback_tag FROM reminder_installations WHERE family_id=?", record.SourceFamily).
			Row().Scan(&callbackTag); err != nil {
			return err
		}
		if len(callbackTag) != sha256.Size {
			return ErrReminderPermission
		}
		if record.Attempt == "" {
			var entropy [48]byte
			if _, err := rand.Read(entropy[:]); err != nil {
				return err
			}
			record.Attempt = hex.EncodeToString(entropy[:16])
			record.Challenge = entropy[16:]
			result := tx.Exec(`UPDATE reminder_apple_handoffs SET attempt=?,challenge=?,destination_family=?,destination_revision=?,destination_build=?
WHERE source_family=? AND attempt IS NULL`,
				record.Attempt, record.Challenge, a.family, to.revision, a.build[:], record.SourceFamily)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrReminderPermission
			}
			if err := s.recordAppleReminderPendingOutcome(tx, record, a.family, at); err != nil {
				return err
			}
		} else if err := requireAppleReminderPendingOutcome(tx, a.family, record.Attempt); err != nil {
			return err
		}
		recovery, err := s.appleReminderHandoffRecovery(tx, to, a, record.Attempt, callbackTag)
		if err != nil {
			return err
		}
		withdrawals, err := readAppleReminderWithdrawals(tx, to.owner, a.family, to.lane)
		if err != nil {
			return err
		}
		destinationReference, err := s.sealAppleReminderSourceReference(to, a, nil, record.Attempt, withdrawals)
		if err != nil {
			return err
		}
		response = appleReminderChallenge{Attempt: record.Attempt, DestinationFamily: a.family, DestinationLane: to.lane,
			Challenge: hex.EncodeToString(record.Challenge), ExpiresAt: record.ExpiresUnix, ServerTime: at.Unix(),
			RecoveryProof: hex.EncodeToString(recovery), DestinationReference: destinationReference}
		if input.SourceReference != "" && input.Attempt != "" && input.Attempt != record.Attempt {
			var oldLive bool
			if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM reminder_apple_handoffs WHERE attempt=? AND expires_unix>?)",
				input.Attempt, at.Unix()).Row().Scan(&oldLive); err != nil {
				return err
			}
			if oldLive {
				return ErrReminderPermission
			}
			response.Supersedes = input.Attempt
		}
		return nil
	})
	return response, err
}

// This proof can only read the current opt-in for the same callback and
// destination. It cannot renew the transfer challenge or move an enrollment.
func (s *ReminderSettings) appleReminderHandoffRecovery(tx *gorm.DB, to appleReminderEndpoint, a appleReminderAuthority, attempt string, tag []byte) ([]byte, error) {
	withdrawals, err := readAppleReminderWithdrawals(tx, to.owner, a.family, to.lane)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte(strings.Join([]string{
		"mychef-apns-current-enrollment-v1", to.owner, to.lane, strconv.FormatInt(to.revision, 10), a.family,
		attempt, hex.EncodeToString(a.device[:]), hex.EncodeToString(a.build[:]),
		strconv.FormatInt(withdrawals.Preference, 10), strconv.FormatInt(withdrawals.Device, 10), hex.EncodeToString(tag),
	}, "\x00")))
	return mac.Sum(nil), nil
}

func (s *ReminderSettings) appleReminderHandoffCurrent(ctx context.Context, a appleReminderAuthority, attempt string, digest [32]byte, proof string) (bool, string, error) {
	receipt, err := hex.DecodeString(proof)
	if !validPersonalID(attempt) || err != nil || len(receipt) != sha256.Size {
		return false, "", ErrReminderInput
	}
	defer clear(receipt)
	tag := s.appleCallbackTag(digest)
	var reference string
	err = s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		to, err := s.appleReminderEndpoint(ctx, tx, a, at)
		if err != nil {
			return err
		}
		expected, err := s.appleReminderHandoffRecovery(tx, to, a, attempt, tag)
		if err != nil {
			return err
		}
		if !hmac.Equal(receipt, expected) {
			return ErrReminderPermission
		}
		var cipher []byte
		err = tx.Raw(`SELECT i.token_cipher`+reminderFamilyActive+`
AND i.family_id=? AND i.identity_lane=? AND i.identity_revision=? AND i.platform='ios'
AND i.provider='apns' AND i.environment='production' AND i.apple_callback_tag=?`,
			to.owner, at.Unix(), at.Unix(), at.Add(-reminderRegistrationMaxAge).Unix(), a.family, to.lane, to.revision, tag).Row().Scan(&cipher)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		withdrawals, err := readAppleReminderWithdrawals(tx, to.owner, a.family, to.lane)
		if err != nil {
			return err
		}
		seal := sha256.Sum256(cipher)
		reference, err = s.sealAppleReminderSourceReference(to, a, seal[:], "", withdrawals)
		return err
	})
	return reference != "", reference, err
}

func (s *ReminderSettings) completeAppleReminderHandoff(ctx context.Context, a appleReminderAuthority, attempt string, proof []byte) error {
	if !validPersonalID(attempt) || len(proof) != sha256.Size {
		return ErrReminderPermission
	}
	return s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		to, err := s.appleReminderEndpoint(ctx, tx, a, at)
		if err != nil {
			return err
		}
		if err := verifyAppleReminderConsent(tx, to, a); err != nil {
			return err
		}
		record, err := readAppleReminderRecord(tx.Raw(appleReminderRecordSQL+" WHERE attempt=?", attempt))
		if err != nil {
			return err
		}
		if !record.permits(a, to, at) {
			return ErrReminderPermission
		}
		if err := s.verifyAppleReminderHandoffSource(ctx, tx, record, a.actor.UserID, at); err != nil {
			return err
		}
		outcome := tx.Exec(`UPDATE reminder_apple_handoff_outcomes SET state='committed'
WHERE destination_family=? AND attempt=? AND state='pending'`, a.family, attempt)
		if outcome.Error != nil {
			return outcome.Error
		}
		if outcome.RowsAffected != 1 {
			return ErrReminderPermission
		}
		permit := appleReminderHandoff{
			sourceFamily: record.SourceFamily, sourceRevision: record.SourceRevision, incarnation: record.Incarnation,
			destinationFamily: a.family, destinationLane: to.lane, destinationRevision: to.revision,
			deadline: time.Unix(record.ExpiresUnix, 0),
			attempt:  attempt,
		}
		copy(permit.sourceSeal[:], record.SourceSeal)
		copy(permit.challenge[:], record.Challenge)
		if err := s.moveAppleReminderEnrollmentIn(ctx, tx, a.actor, permit, proof, at); err != nil {
			return err
		}
		_, cipher, err := appleReminderSource(tx, a.family, to.lane, to.revision, to.owner, at)
		if err != nil {
			return err
		}
		seal := sha256.Sum256(cipher)
		if err := tx.Exec(`INSERT INTO reminder_apple_handoff_receipts
(attempt,destination_family,destination_revision,incarnation,device,destination_build,destination_seal,expires_unix)
VALUES(?,?,?,?,?,?,?,?)`, attempt, a.family, to.revision, to.owner, a.device[:], a.build[:], seal[:], record.ExpiresUnix).Error; err != nil {
			return err
		}
		result := tx.Exec("DELETE FROM reminder_apple_handoffs WHERE attempt=?", attempt)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrReminderPermission
		}
		return nil
	})
}

func (s *ReminderSettings) appleReminderHandoffConfirmed(ctx context.Context, a appleReminderAuthority, attempt string) (bool, error) {
	if !validPersonalID(attempt) {
		return false, ErrReminderPermission
	}
	err := s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		to, err := s.appleReminderEndpoint(ctx, tx, a, at)
		if err != nil {
			return err
		}
		var destinationSeal []byte
		err = tx.Raw(`SELECT destination_seal FROM reminder_apple_handoff_receipts
WHERE attempt=? AND destination_family=? AND destination_revision=? AND incarnation=?
AND device=? AND destination_build=? AND expires_unix>?`,
			attempt, a.family, to.revision, to.owner, a.device[:], a.build[:], at.Unix()).Row().Scan(&destinationSeal)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReminderPermission
		}
		if err != nil {
			return err
		}
		_, cipher, err := appleReminderSource(tx, a.family, to.lane, to.revision, to.owner, at)
		if err != nil {
			return err
		}
		seal := sha256.Sum256(cipher)
		if !bytes.Equal(seal[:], destinationSeal) {
			return ErrReminderPermission
		}
		return nil
	})
	return err == nil, err
}
