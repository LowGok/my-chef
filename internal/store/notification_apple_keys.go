package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"

	"gorm.io/gorm"
)

// The App Attest verifier supplies the app and environment from server config.
// The request fence supplies the authenticated actor, family and lane.
type AppleReminderKeyScope struct {
	Actor      PersonalActor
	Family     string
	Lane       string
	AppIDHash  [32]byte
	Production bool
}

type AppleReminderKey struct {
	PublicKeyDER []byte
	Counter      uint32
}

func (s *ReminderSettings) RegisterAppleReminderKey(ctx context.Context, scope AppleReminderKeyScope, keyID [32]byte, publicKeyDER []byte, claim AppleReminderEnrollmentClaim) error {
	if keyID == [32]byte{} || len(publicKeyDER) == 0 || len(publicKeyDER) > 512 ||
		scope.AppIDHash == [32]byte{} || !validPersonalID(claim.id) {
		return ErrReminderPermission
	}
	return s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		endpoint, err := s.appleReminderActorEndpoint(ctx, tx, scope.Actor, scope.Family, scope.Lane, at)
		if err != nil {
			return err
		}
		consent, err := currentAppleReminderConsent(tx, endpoint, scope.Family)
		if err != nil {
			return err
		}
		// Retiring the exact claim and installing the key are one write. If
		// the challenge was replaced or retired, clock rollback cannot revive it.
		retired := tx.Exec(`DELETE FROM reminder_apple_bootstraps WHERE family_id=? AND operation='enroll'
AND id=? AND lane=? AND identity_revision=? AND request_digest=? AND enrollment_claimed=1 AND expires_unix>?
AND preference_revision=? AND device_revision=?`, scope.Family, claim.id, endpoint.lane, endpoint.revision,
			claim.digest[:], at.Unix(), consent.preference, consent.device)
		if retired.Error != nil {
			return retired.Error
		}
		if retired.RowsAffected != 1 {
			return ErrReminderPermission
		}
		result := tx.Exec(`INSERT INTO reminder_apple_attest_keys(incarnation,key_id,app_id_hash,production,public_key_der)
VALUES(?,?,?,?,?) ON CONFLICT(key_id) DO NOTHING`, endpoint.owner, keyID[:], scope.AppIDHash[:], scope.Production, publicKeyDER)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 {
			return nil
		}
		existing, err := readAppleReminderKey(tx, scope, keyID, endpoint.owner)
		if err != nil {
			return err
		}
		if !bytes.Equal(existing.PublicKeyDER, publicKeyDER) {
			return ErrReminderPermission
		}
		return nil
	})
}

func (s *ReminderSettings) LoadAppleReminderKey(ctx context.Context, scope AppleReminderKeyScope, keyID [32]byte) (AppleReminderKey, error) {
	var key AppleReminderKey
	if keyID == [32]byte{} {
		return key, ErrReminderPermission
	}
	err := s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		owner, err := s.appleReminderKeyOwner(ctx, tx, scope)
		if err != nil {
			return err
		}
		key, err = readAppleReminderKey(tx, scope, keyID, owner)
		return err
	})
	return key, err
}

func (s *ReminderSettings) AdvanceAppleReminderCounter(ctx context.Context, scope AppleReminderKeyScope, keyID [32]byte, previous, next uint32) error {
	if keyID == [32]byte{} || next <= previous {
		return ErrReminderPermission
	}
	return s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		owner, err := s.appleReminderKeyOwner(ctx, tx, scope)
		if err != nil {
			return err
		}
		result := tx.Exec(`UPDATE reminder_apple_attest_keys SET counter=?
WHERE key_id=? AND app_id_hash=? AND production=? AND incarnation=? AND counter=?`,
			next, keyID[:], scope.AppIDHash[:], scope.Production, owner, previous)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrReminderPermission
		}
		return nil
	})
}

func (s *ReminderSettings) appleReminderKeyOwner(ctx context.Context, tx *gorm.DB, scope AppleReminderKeyScope) (string, error) {
	if scope.AppIDHash == [32]byte{} || (scope.Lane != "app" && scope.Lane != PublicNativeLane) {
		return "", ErrReminderPermission
	}
	endpoint, err := s.appleReminderActorEndpoint(ctx, tx, scope.Actor, scope.Family, scope.Lane, s.now())
	return endpoint.owner, err
}

func readAppleReminderKey(tx *gorm.DB, scope AppleReminderKeyScope, keyID [32]byte, owner string) (AppleReminderKey, error) {
	var key AppleReminderKey
	err := tx.Raw(`SELECT public_key_der,counter FROM reminder_apple_attest_keys
WHERE key_id=? AND app_id_hash=? AND production=? AND incarnation=?`, keyID[:], scope.AppIDHash[:], scope.Production, owner).Row().
		Scan(&key.PublicKeyDER, &key.Counter)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrReminderPermission
	}
	return key, err
}
