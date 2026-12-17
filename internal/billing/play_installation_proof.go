package billing

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"regexp"
	"time"
)

type PlayInstallationAction string

const (
	PlayInstallationLaunch  PlayInstallationAction = "launch"
	PlayInstallationRefusal PlayInstallationAction = "refusal"
)

var (
	playInstallationUUID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
	playInstallationSKU  = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,256}$`)
)

// PlayInstallationProof is built from trusted server state. Challenge must
// be durably consumed by the operation that accepts this signature. The proof
// does not itself authorize checkout or release an outstanding attempt.
type PlayInstallationProof struct {
	Action                                  PlayInstallationAction
	Installation, Scope, Challenge, Session [sha256.Size]byte
	Permit                                  [sha256.Size]byte
	Owner, Family, Attempt, Binding         string
	Environment                             Environment
	Product, BasePlan                       string
	Interval                                Interval
}

// The transcript stays on the server. Each field has a four-byte big-endian
// size followed by its original bytes.
func (p PlayInstallationProof) transcript() ([]byte, error) {
	zero := [sha256.Size]byte{}
	switch p.Action {
	case PlayInstallationLaunch:
		if p.Permit != zero {
			return nil, ErrPurchaseBinding
		}
	case PlayInstallationRefusal:
		if p.Permit == zero {
			return nil, ErrPurchaseBinding
		}
	default:
		return nil, ErrPurchaseBinding
	}
	if p.Installation == zero || p.Scope == zero || p.Challenge == zero || p.Session == zero ||
		!validOwner(p.Owner) || !validOwner(p.Family) || !playInstallationUUID.MatchString(p.Attempt) ||
		!playInstallationUUID.MatchString(p.Binding) || !validOffer(Play, p.Environment, p.Interval) ||
		!playInstallationSKU.MatchString(p.Product) || !playInstallationSKU.MatchString(p.BasePlan) {
		return nil, ErrPurchaseBinding
	}
	var message []byte
	for _, field := range []string{"mychef/play-installation/v1", string(p.Action), AppSandboxBundle,
		string(p.Installation[:]), string(p.Scope[:]), string(p.Challenge[:]), string(p.Session[:]),
		string(p.Permit[:]), p.Owner, p.Family, p.Attempt, p.Binding, string(p.Environment),
		p.Product, p.BasePlan, string(p.Interval)} {
		message = binary.BigEndian.AppendUint32(message, uint32(len(field)))
		message = append(message, field...)
	}
	return message, nil
}

// signingPayload is the opaque SHA-256 digest that the installed key signs
// using SHA256withECDSA. The transcript's session and account stay on the server.
func (p PlayInstallationProof) signingPayload() ([32]byte, error) {
	data, err := p.transcript()
	if err != nil {
		return [32]byte{}, err
	}
	defer clear(data)
	return sha256.Sum256(data), nil
}

// VerifyProof uses the original enrolled public key under the current approved
// build authority, and rechecks every certificate's status before verification.
func (v *AndroidKeyAttestationVerifier) VerifyProof(i AndroidInstallation, p PlayInstallationProof,
	signature []byte, status *AndroidAttestationStatus, now time.Time) error {
	if v == nil || v.play == nil || i.key == nil || len(i.serials) == 0 ||
		i.id != p.Installation || i.scope != p.Scope || i.scope != v.play.cfg.Scope ||
		i.authority != v.play.authorityDigest || now.Before(i.checked) || !now.Before(i.expires) ||
		len(signature) == 0 || len(signature) > 80 {
		return ErrPurchaseBinding
	}
	if err := status.check(i.serials, now); err != nil {
		return err
	}
	payload, err := p.signingPayload()
	if err != nil {
		return err
	}
	digest := sha256.Sum256(payload[:])
	if !ecdsa.VerifyASN1(i.key, digest[:], signature) {
		return ErrPurchaseBinding
	}
	return nil
}
