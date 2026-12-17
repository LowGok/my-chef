package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"

	"gorm.io/gorm"
)

const appleReminderBootstrapTTL = 90 * time.Second

type AppleReminderBootstrapInput struct {
	Operation string `json:"operation"`
	AppleReminderActionInput
}

type AppleReminderBootstrap struct {
	Bootstrap         string `json:"bootstrap"`
	ClientDataHash    string `json:"clientDataHash"`
	ExpiresAt         int64  `json:"expiresAt"`
	ServerTime        int64  `json:"serverTime"`
	EnrollmentReceipt string `json:"enrollmentReceipt,omitempty"`
}

type appleReminderBootstrapProof struct {
	hash       [32]byte
	consent    appleReminderConsent
	enrollment AppleReminderEnrollmentClaim
}

// AppleReminderEnrollmentClaim can only be constructed when an enrollment
// challenge is consumed. Its durable row must still exist at the key write.
type AppleReminderEnrollmentClaim struct {
	id     string
	digest [32]byte
}

func (s *ReminderSettings) IssueAppleReminderBootstrap(ctx context.Context, actor PersonalActor, family, lane string, input AppleReminderBootstrapInput) (AppleReminderBootstrap, error) {
	var response AppleReminderBootstrap
	digest, proof, err := appleReminderRequestBinding(actor, family, lane, input.Operation, input.AppleReminderActionInput)
	if err != nil {
		return response, err
	}
	clear(proof)
	var entropy [48]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return response, err
	}
	id := hex.EncodeToString(entropy[:16])
	h := sha256.New()
	_, _ = h.Write([]byte("mychef-apns-attestation-v1\x00"))
	_, _ = h.Write(entropy[:])
	_, _ = h.Write(digest[:])
	clientDataHash := h.Sum(nil)
	err = s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		endpoint, err := s.appleReminderActorEndpoint(ctx, tx, actor, family, lane, at)
		if err != nil {
			return err
		}
		var consent appleReminderConsent
		switch input.Operation {
		case "enroll", "prepare", "issue", "complete", "cancel-transfer", "reserve", "register":
			consent, err = currentAppleReminderConsent(tx, endpoint, family)
			if err != nil {
				return err
			}
		}
		expires := at.Add(appleReminderBootstrapTTL).Unix()
		err = tx.Exec(`INSERT INTO reminder_apple_bootstraps
(family_id,operation,id,lane,identity_revision,request_digest,client_data_hash,expires_unix,preference_revision,device_revision)
VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(family_id,operation) DO UPDATE SET
id=excluded.id,lane=excluded.lane,identity_revision=excluded.identity_revision,
request_digest=excluded.request_digest,client_data_hash=excluded.client_data_hash,expires_unix=excluded.expires_unix,
preference_revision=excluded.preference_revision,device_revision=excluded.device_revision,enrollment_claimed=0`,
			family, input.Operation, id, lane, endpoint.revision, digest[:], clientDataHash, expires, consent.preference, consent.device).Error
		if err != nil {
			return err
		}
		response = AppleReminderBootstrap{Bootstrap: id, ClientDataHash: base64.StdEncoding.EncodeToString(clientDataHash), ExpiresAt: expires, ServerTime: at.Unix()}
		if input.Operation == "enroll" {
			response.EnrollmentReceipt = s.appleReminderEnrollmentReceipt(endpoint, family, id, input.EnrollmentKey)
		}
		return nil
	})
	return response, err
}

// Consume the bootstrap before calling the verifier. A malformed or
// incorrectly scoped payload is rejected first. An attempted verification uses
// the challenge even on verifier denial. An enrollment keeps a short-lived
// claim which the key writer must retire atomically. It cannot be reused.
func (s *ReminderSettings) consumeAppleReminderBootstrap(ctx context.Context, actor PersonalActor, family, lane, action, id string, digest [32]byte) (appleReminderBootstrapProof, error) {
	var proof appleReminderBootstrapProof
	err := s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		at := s.now()
		endpoint, err := s.appleReminderActorEndpoint(ctx, tx, actor, family, lane, at)
		if err != nil {
			return err
		}
		var data []byte
		const match = ` WHERE family_id=? AND operation=? AND id=? AND lane=? AND identity_revision=?
AND request_digest=? AND expires_unix>? AND enrollment_claimed=0
RETURNING client_data_hash,preference_revision,device_revision`
		statement := "DELETE FROM reminder_apple_bootstraps" + match
		if action == "enroll" {
			statement = "UPDATE reminder_apple_bootstraps SET enrollment_claimed=1" + match
			proof.enrollment = AppleReminderEnrollmentClaim{id: id, digest: digest}
		}
		err = tx.Raw(statement, family, action, id, lane, endpoint.revision, digest[:], at.Unix()).Row().
			Scan(&data, &proof.consent.preference, &proof.consent.device)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReminderPermission
		}
		if err != nil {
			return err
		}
		if len(data) != len(proof.hash) {
			return ErrReminderPermission
		}
		copy(proof.hash[:], data)
		return nil
	})
	return proof, err
}
