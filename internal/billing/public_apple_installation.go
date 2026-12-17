package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"
)

type PublicAppleInstallation struct {
	Slot       string `json:"slot"`
	Registered bool   `json:"registered"`
}

func (a *PublicAppleCheckout) requireEnrollmentAdmission(ctx context.Context, db reader) error {
	generation := a.registry.Journal.generation
	var allowed bool
	if err := db.QueryRowContext(ctx, `SELECT `+currentGenerationSQL+`=? AND `+approvedPublicCheckoutGate,
		generation, a.revision, a.scope[:], generation).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return ErrUnresolved
	}
	return nil
}

// EnrollmentContext lets the native client find the key it saved before
// submitting the attestation, even if the successful response was lost.
func (a *PublicAppleCheckout) EnrollmentContext(ctx context.Context, actor PublicAppleActor) (PublicAppleInstallation, error) {
	if !actor.valid() {
		return PublicAppleInstallation{}, ErrPurchaseBinding
	}
	authority, err := a.registry.scope(actor.Owner, actor.Family)
	if err != nil {
		return PublicAppleInstallation{}, err
	}
	db := a.registry.Journal.db
	if err := a.requireEnrollmentAdmission(ctx, db); err != nil {
		return PublicAppleInstallation{}, err
	}
	_, err = a.registry.enrolledInstance(ctx, db, actor.Owner, actor.Family)
	if err != nil && !errors.Is(err, ErrPurchaseBinding) {
		return PublicAppleInstallation{}, err
	}
	slot := sha256.Sum256([]byte("mychef/public-apple-installation/v1\x00" + actor.Owner + "\x00" +
		actor.Family + "\x00" + string(authority[:])))
	return PublicAppleInstallation{Slot: base64.RawURLEncoding.EncodeToString(slot[:]), Registered: err == nil}, nil
}

func (a *PublicAppleCheckout) BeginEnrollment(ctx context.Context, actor PublicAppleActor, now time.Time) ([sha256.Size]byte, error) {
	if !actor.valid() {
		return [sha256.Size]byte{}, ErrPurchaseBinding
	}
	return a.registry.beginEnrollment(ctx, actor.Owner, actor.Family, a.enrollmentBinding(actor.Access), now, a.enrollmentFence)
}

func (a *PublicAppleCheckout) Enroll(ctx context.Context, actor PublicAppleActor, challenge, id [sha256.Size]byte,
	proof []byte, withLiveSession func(func() error) error, clock func() time.Time) error {
	if !actor.valid() {
		return ErrPurchaseBinding
	}
	if err := a.requireEnrollmentAdmission(ctx, a.registry.Journal.db); err != nil {
		return err
	}
	return a.registry.enroll(ctx, actor.Owner, actor.Family, a.enrollmentBinding(actor.Access), challenge, id, proof, withLiveSession, clock, a.enrollmentFence)
}

func (a *PublicAppleCheckout) enrollmentBinding(access [sha256.Size]byte) [sha256.Size]byte {
	binding := []byte("mychef/public-apple-enrollment/v1\x00")
	binding = append(binding, access[:]...)
	binding = append(binding, a.scope[:]...)
	return sha256.Sum256(binary.BigEndian.AppendUint64(binding, uint64(a.revision)))
}

func (a *PublicAppleCheckout) enrollmentFence(ctx context.Context, tx *sql.Tx) error {
	return a.requireEnrollmentAdmission(ctx, tx)
}
