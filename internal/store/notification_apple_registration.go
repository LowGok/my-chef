package store

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"gorm.io/gorm"
)

const appleRegistrationTTL = 60 * time.Second

// A bootstrap captures both scopes of consent. The preference revision
// covers account-level edits. The family revision changes on device opt-out.
type appleReminderConsent struct {
	preference int64
	device     int64
}

func currentAppleReminderConsent(tx *gorm.DB, endpoint appleReminderEndpoint, family string) (appleReminderConsent, error) {
	var consent appleReminderConsent
	err := tx.Raw(`SELECT revision,coalesce((SELECT revision FROM reminder_apple_device_withdrawals WHERE family_id=?),0)
FROM reminder_preferences WHERE incarnation=? AND public_app=?`, family, endpoint.owner,
		endpoint.lane == PublicNativeLane).Row().Scan(&consent.preference, &consent.device)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrReminderPermission
	}
	return consent, err
}

func verifyAppleReminderConsent(tx *gorm.DB, endpoint appleReminderEndpoint, a appleReminderAuthority) error {
	current, err := currentAppleReminderConsent(tx, endpoint, a.family)
	if err != nil {
		return err
	}
	if a.consent.preference <= 0 || current != a.consent {
		return ErrReminderPermission
	}
	return nil
}

func appleCallbackDigest(token []byte) ([32]byte, error) {
	if !apnsTokenShape.Match(token) {
		return [32]byte{}, ErrReminderInput
	}
	raw := make([]byte, hex.DecodedLen(len(token)))
	defer clear(raw)
	if _, err := hex.Decode(raw, token); err != nil {
		return [32]byte{}, ErrReminderInput
	}
	return appleCallbackDigestRaw(raw), nil
}

func appleCallbackDigestRaw(raw []byte) [32]byte {
	return sha256.Sum256(append([]byte("mychef-apns-callback-v1\x00"), raw...))
}

func (s *ReminderSettings) appleCallbackTag(digest [32]byte) []byte {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte("reminder-apns-digest-v1\x00"))
	_, _ = mac.Write(digest[:])
	return mac.Sum(nil)
}

// BackfillAppleReminderCallbacks indexes only existing authenticated ciphertext.
// It is safe to retry. An incomplete index fails the fresh-registration check
// closed, while ordinary provider routing and sends keep their current rules.
func (s *ReminderSettings) BackfillAppleReminderCallbacks(ctx context.Context) error {
	return s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for {
			var rows []struct {
				FamilyID    string
				Incarnation string
				TokenTag    []byte
				TokenCipher []byte
			}
			if err := tx.Raw(`SELECT family_id,incarnation,token_tag,token_cipher FROM reminder_installations
WHERE provider='apns' AND apple_callback_tag IS NULL ORDER BY family_id LIMIT 128`).Scan(&rows).Error; err != nil {
				return err
			}
			if len(rows) == 0 {
				return nil
			}
			for _, row := range rows {
				plain, err := s.vault.Open(nil, nil, row.TokenCipher, []byte(row.Incarnation+":"+row.FamilyID+":apns"))
				if err != nil {
					return ErrReminderPermission
				}
				digest, err := appleCallbackDigest(plain)
				legacyTagMatches := hmac.Equal(row.TokenTag, s.reminderTokenTag("apns", plain))
				clear(plain)
				if err != nil || !legacyTagMatches {
					return ErrReminderPermission
				}
				result := tx.Exec(`UPDATE reminder_installations SET apple_callback_tag=?
WHERE family_id=? AND apple_callback_tag IS NULL`, s.appleCallbackTag(digest), row.FamilyID)
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected != 1 {
					return ErrReminderPermission
				}
			}
		}
	})
}

func appleRegistrationAvailable(tx *gorm.DB, family string, tag []byte, at time.Time) error {
	var reserved bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM reminder_apple_registration_permits
WHERE expires_unix>? AND (family_id=? OR callback_tag=?))`, at.Unix(), family, tag).Row().Scan(&reserved); err != nil {
		return err
	}
	if reserved {
		return ErrReminderPermission
	}
	return nil
}

// A destination may refresh a token enrolled for its account on the same
// production lane. A retained token on any other lane or account, and any
// incomplete legacy index, get the same generic denial.
func appleFreshCallback(tx *gorm.DB, endpoint appleReminderEndpoint, tag []byte) error {
	var unavailable bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM reminder_installations WHERE provider='apns' AND apple_callback_tag IS NULL)
OR EXISTS(SELECT 1 FROM reminder_installations WHERE apple_callback_tag=?
AND (incarnation<>? OR identity_lane<>? OR environment<>'production'))`, tag, endpoint.owner, endpoint.lane).Row().Scan(&unavailable); err != nil {
		return err
	}
	if unavailable {
		return ErrReminderPermission
	}
	return nil
}

type appleReminderRegistrationPermit struct {
	Permit     string `json:"permit"`
	ExpiresAt  int64  `json:"expiresAt"`
	ServerTime int64  `json:"serverTime"`
}

func (s *ReminderSettings) reserveAppleReminderRegistration(ctx context.Context, a appleReminderAuthority, digest [32]byte) (appleReminderRegistrationPermit, error) {
	var issued appleReminderRegistrationPermit
	if digest == [32]byte{} {
		return issued, ErrReminderInput
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return issued, err
	}
	defer clear(secret[:])
	seal := sha256.Sum256(secret[:])
	tag := s.appleCallbackTag(digest)
	err := s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		endpoint, err := s.appleReminderEndpoint(ctx, tx, a, at)
		if err != nil {
			return err
		}
		if err := verifyAppleReminderConsent(tx, endpoint, a); err != nil {
			return err
		}
		if err := appleFreshCallback(tx, endpoint, tag); err != nil {
			return err
		}
		if err := tx.Exec("DELETE FROM reminder_apple_registration_permits WHERE expires_unix<=?", at.Unix()).Error; err != nil {
			return err
		}
		// If a response was lost, only the same scope can replace its permit.
		var elsewhere bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM reminder_apple_registration_permits
WHERE callback_tag=? AND family_id<>?)`, tag, a.family).Row().Scan(&elsewhere); err != nil {
			return err
		}
		if elsewhere {
			return ErrReminderPermission
		}
		expiry := at.Add(appleRegistrationTTL).Unix()
		result := tx.Exec(`INSERT INTO reminder_apple_registration_permits
(family_id,incarnation,lane,revision,preference_revision,device_revision,callback_tag,device,build,permit_hash,expires_unix)
VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(family_id) DO UPDATE SET
permit_hash=excluded.permit_hash,expires_unix=excluded.expires_unix
WHERE incarnation=excluded.incarnation AND lane=excluded.lane AND revision=excluded.revision
AND preference_revision=excluded.preference_revision AND device_revision=excluded.device_revision
AND callback_tag=excluded.callback_tag AND device=excluded.device AND build=excluded.build`,
			a.family, endpoint.owner, endpoint.lane, endpoint.revision, a.consent.preference, a.consent.device,
			tag, a.device[:], a.build[:], seal[:], expiry)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrReminderPermission
		}
		issued = appleReminderRegistrationPermit{Permit: hex.EncodeToString(secret[:]), ExpiresAt: expiry, ServerTime: at.Unix()}
		return nil
	})
	if err != nil {
		return appleReminderRegistrationPermit{}, err
	}
	return issued, nil
}

func (s *ReminderSettings) registerReservedAppleReminder(ctx context.Context, a appleReminderAuthority, permit, token string) error {
	if !canonicalAppleReminderHex(permit) {
		return ErrReminderInput
	}
	secret, err := hex.DecodeString(permit)
	if err != nil {
		return ErrReminderInput
	}
	defer clear(secret)
	seal := sha256.Sum256(secret)
	digest, err := appleCallbackDigest([]byte(token))
	if err != nil {
		return err
	}
	tag := s.appleCallbackTag(digest)
	return s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		endpoint, err := s.appleReminderEndpoint(ctx, tx, a, at)
		if err != nil {
			return err
		}
		if err := verifyAppleReminderConsent(tx, endpoint, a); err != nil {
			return err
		}
		if err := appleFreshCallback(tx, endpoint, tag); err != nil {
			return err
		}
		result := tx.Exec(`DELETE FROM reminder_apple_registration_permits
WHERE family_id=? AND incarnation=? AND lane=? AND revision=? AND preference_revision=? AND device_revision=?
AND callback_tag=? AND device=? AND build=? AND permit_hash=? AND expires_unix>?`,
			a.family, endpoint.owner, endpoint.lane, endpoint.revision, a.consent.preference, a.consent.device,
			tag, a.device[:], a.build[:], seal[:], at.Unix())
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrReminderPermission
		}
		return s.registerReminderIn(ctx, tx, a.actor, a.family, "ios", "apns", token, at)
	})
}
