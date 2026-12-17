package store

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

type AppleReminderEnrollmentRecovery struct {
	Bootstrap     string `json:"bootstrap"`
	EnrollmentKey string `json:"enrollmentKey"`
	Receipt       string `json:"receipt"`
}

func appleReminderEnrollmentReceiptBinding(owner, id, key string) []byte {
	return []byte("mychef-apns-enrollment-result-v2\x00" + owner + "\x00" + id + "\x00" + key)
}

func (s *ReminderSettings) appleReminderEnrollmentReceipt(endpoint appleReminderEndpoint, family, id, key string) string {
	origin := []byte(family + "\x00" + endpoint.lane + "\x00" + strconv.FormatInt(endpoint.revision, 10))
	receipt := s.vault.Seal(nil, nil, origin, appleReminderEnrollmentReceiptBinding(endpoint.owner, id, key))
	return base64.StdEncoding.EncodeToString(receipt)
}

// RecoverAppleReminderEnrollment reconciles one issued enrollment without
// authorizing an assertion or a new key. The receipt only names one attempt.
// The same account can also recover after its former family no longer
// has authority. Closing the exact attempt and reading its result serialize
// with the key writer, including on a concurrent delivery or clock rollback.
func (s *ReminderSettings) RecoverAppleReminderEnrollment(ctx context.Context, actor PersonalActor, family, lane string, input AppleReminderEnrollmentRecovery) (bool, error) {
	if !validPersonalID(input.Bootstrap) || !canonicalAppleReminderHex(input.EnrollmentKey) ||
		(lane != "app" && lane != PublicNativeLane) {
		return false, ErrReminderInput
	}
	key, _ := hex.DecodeString(input.EnrollmentKey)
	receipt, err := appleReminderDecode(input.Receipt, 256)
	if err != nil {
		return false, err
	}
	defer clear(receipt)
	var enrolled bool
	err = s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		endpoint, err := s.appleReminderActorEndpoint(ctx, tx, actor, family, lane, at)
		if err != nil {
			return err
		}
		rawOrigin, err := s.vault.Open(nil, nil, receipt,
			appleReminderEnrollmentReceiptBinding(endpoint.owner, input.Bootstrap, input.EnrollmentKey))
		if err != nil {
			return ErrReminderPermission
		}
		defer clear(rawOrigin)
		origin := strings.Split(string(rawOrigin), "\x00")
		if len(origin) != 3 || !validPersonalID(origin[0]) || (origin[1] != "app" && origin[1] != PublicNativeLane) {
			return ErrReminderPermission
		}
		oldFamily, oldLane := origin[0], origin[1]
		oldRevision, err := strconv.ParseInt(origin[2], 10, 64)
		if err != nil || oldRevision <= 0 {
			return ErrReminderPermission
		}
		if oldFamily != family || oldLane != lane || oldRevision != endpoint.revision {
			var oldLive bool
			err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM native_families f JOIN sessions a ON a.hash=f.anchor_hash
WHERE f.id=? AND f.identity_lane=? AND f.identity_revision=? AND f.expires_unix>? AND a.expires_unix>?
AND `+reminderFamilyPolicy+")", oldFamily, oldLane, oldRevision, at.Unix(), at.Unix()).Row().Scan(&oldLive)
			if err != nil {
				return err
			}
			if oldLive {
				return ErrReminderPermission
			}
		}
		if err := tx.Exec(`DELETE FROM reminder_apple_bootstraps WHERE family_id=? AND operation='enroll'
AND id=? AND lane=? AND identity_revision=?`, oldFamily, input.Bootstrap, oldLane, oldRevision).Error; err != nil {
			return err
		}
		return tx.Raw(`SELECT EXISTS(SELECT 1 FROM reminder_apple_attest_keys WHERE incarnation=? AND key_id=? AND production=1)`,
			endpoint.owner, key).Row().Scan(&enrolled)
	})
	return enrolled, err
}
