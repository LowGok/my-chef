package billing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"time"
)

const playEnrollmentLifetime = 5 * time.Minute

const playInstallationRegistrySchema = `
CREATE TABLE IF NOT EXISTS billing_play_installation_enrollments(
 incarnation TEXT NOT NULL, family TEXT NOT NULL, environment TEXT NOT NULL CHECK(environment IN ('production','sandbox')),
 session_digest BLOB NOT NULL CHECK(length(session_digest)=32), scope BLOB NOT NULL CHECK(length(scope)=32),
 authority BLOB NOT NULL CHECK(length(authority)=32), digest BLOB NOT NULL CHECK(length(digest)=32),
 issued_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL CHECK(expires_ns>issued_ns), generation TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK(revision>0),
 PRIMARY KEY(incarnation,family,environment)
) STRICT;
CREATE INDEX IF NOT EXISTS billing_play_installation_enrollment_expiry ON billing_play_installation_enrollments(expires_ns);
CREATE TABLE IF NOT EXISTS billing_play_installation_keys(
 incarnation TEXT NOT NULL, family TEXT NOT NULL, environment TEXT NOT NULL CHECK(environment IN ('production','sandbox')),
 scope BLOB NOT NULL CHECK(length(scope)=32), authority BLOB NOT NULL CHECK(length(authority)=32),
 key_id BLOB NOT NULL UNIQUE CHECK(length(key_id)=32), public_key BLOB NOT NULL CHECK(length(public_key) BETWEEN 1 AND 128),
 serials TEXT NOT NULL CHECK(length(serials) BETWEEN 1 AND 512),
 issued_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL CHECK(expires_ns>issued_ns),
 PRIMARY KEY(incarnation,family,environment,scope,authority)
) STRICT;
`

// PlayInstallationSession is derived from the verified native access. Request
// data must not supply the account incarnation, family or access digest.
type PlayInstallationSession struct {
	Owner, Family string
	Access        [sha256.Size]byte
}

type PlayInstallationRegistry struct {
	Journal  *Journal
	Verifier *AndroidKeyAttestationVerifier
	Revision int64
}

func (r PlayInstallationRegistry) matches(actor PlayInstallationSession) bool {
	return r.Journal != nil && r.Journal.generation != "" && r.Verifier != nil && r.Verifier.play != nil &&
		r.Verifier.roots != nil && r.Revision > 0 && validOwner(actor.Owner) &&
		validOwner(actor.Family) && actor.Access != ([sha256.Size]byte{})
}

// BeginEnrollment runs inside the caller's verified session fence.
func (r PlayInstallationRegistry) BeginEnrollment(ctx context.Context, actor PlayInstallationSession, status *AndroidAttestationStatus, now time.Time) ([sha256.Size]byte, error) {
	if !r.matches(actor) || now.IsZero() {
		return [sha256.Size]byte{}, ErrPurchaseBinding
	}
	var nonce [sha256.Size]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return [sha256.Size]byte{}, err
	}
	digest := sha256.Sum256(nonce[:])
	v := r.Verifier.play
	err := transaction(ctx, r.Journal.db, func(tx *sql.Tx) error {
		if err := r.Journal.requireRuntime(ctx, tx); err != nil {
			return err
		}
		if err := r.requireApproval(ctx, tx); err != nil {
			return err
		}
		if err := status.check(nil, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM billing_play_installation_enrollments WHERE expires_ns<=?`, timeNS(now)); err != nil {
			return err
		}
		return transition(ctx, tx, `INSERT INTO billing_play_installation_enrollments
 (incarnation,family,environment,session_digest,scope,authority,digest,issued_ns,expires_ns,generation,revision)
 SELECT ?,?,?,?,?,?,?,?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=? AND d.state!='cancelled')
 AND NOT EXISTS(SELECT 1 FROM billing_play_installation_keys WHERE incarnation=? AND family=? AND environment=? AND scope=? AND authority=?)
 ON CONFLICT(incarnation,family,environment) DO UPDATE SET session_digest=excluded.session_digest,scope=excluded.scope,
 authority=excluded.authority,digest=excluded.digest,issued_ns=excluded.issued_ns,expires_ns=excluded.expires_ns,generation=excluded.generation,revision=excluded.revision`,
			actor.Owner, actor.Family, Production, actor.Access[:], v.cfg.Scope[:], v.authorityDigest[:], digest[:],
			timeNS(now), timeNS(now.Add(playEnrollmentLifetime)), r.Journal.generation, r.Revision,
			actor.Owner, actor.Owner, actor.Family, Production, v.cfg.Scope[:], v.authorityDigest[:])
	})
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return nonce, nil
}

const playEnrollmentWhere = ` WHERE incarnation=? AND family=? AND environment=? AND session_digest=? AND scope=? AND authority=?
 AND digest=? AND issued_ns<=? AND expires_ns>? AND generation=? AND revision=? AND ` + currentGenerationSQL + `=?
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=billing_play_installation_enrollments.incarnation AND d.state!='cancelled')`

// Enroll verifies the chain, then consumes the nonce only in the same journal
// write that stores the verified key. The caller must fence the current session.
func (r PlayInstallationRegistry) Enroll(ctx context.Context, actor PlayInstallationSession, nonce [sha256.Size]byte, certs [][]byte,
	status *AndroidAttestationStatus, withLiveSession func(func() error) error, clock func() time.Time) ([sha256.Size]byte, error) {
	zero := [sha256.Size]byte{}
	if !r.matches(actor) || nonce == zero || withLiveSession == nil {
		return zero, ErrPurchaseBinding
	}
	if clock == nil {
		clock = time.Now
	}
	v := r.Verifier.play
	digest := sha256.Sum256(nonce[:])
	args := func(at time.Time) []any {
		return []any{actor.Owner, actor.Family, Production, actor.Access[:], v.cfg.Scope[:], v.authorityDigest[:],
			digest[:], timeNS(at), timeNS(at), r.Journal.generation, r.Revision, r.Journal.generation}
	}
	now := clock()
	if err := r.requireApproval(ctx, r.Journal.db); err != nil {
		return zero, err
	}
	var eligible bool
	if err := r.Journal.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_play_installation_enrollments`+
		playEnrollmentWhere+`)`, args(now)...).Scan(&eligible); err != nil {
		return zero, err
	}
	if !eligible {
		return zero, ErrUnresolved
	}
	enrolled, err := r.Verifier.VerifyEnrollment(certs, nonce, status, now)
	if err != nil {
		return zero, err
	}
	point, err := x509.MarshalPKIXPublicKey(enrolled.key)
	if err != nil || len(point) > 128 || sha256.Sum256(point) != enrolled.id {
		return zero, ErrPurchaseBinding
	}
	serials, err := json.Marshal(enrolled.serials)
	if err != nil {
		return zero, err
	}
	var committed bool
	err = withLiveSession(func() error {
		err := transaction(ctx, r.Journal.db, func(tx *sql.Tx) error {
			at := clock()
			if err := r.requireApproval(ctx, tx); err != nil {
				return err
			}
			if !at.Before(enrolled.expires) {
				return ErrPurchaseBinding
			}
			if err := status.check(enrolled.serials, at); err != nil {
				return err
			}
			if err := transition(ctx, tx, `DELETE FROM billing_play_installation_enrollments`+playEnrollmentWhere, args(at)...); err != nil {
				return err
			}
			return transition(ctx, tx, `INSERT INTO billing_play_installation_keys
 (incarnation,family,environment,scope,authority,key_id,public_key,serials,issued_ns,expires_ns)
 VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, actor.Owner, actor.Family, Production, enrolled.scope[:],
				enrolled.authority[:], enrolled.id[:], point, string(serials), timeNS(now), timeNS(enrolled.expires))
		})
		committed = err == nil
		return err
	})
	if err != nil {
		return zero, err
	}
	if !committed {
		return zero, ErrUnresolved
	}
	return enrolled.id, nil
}

// EnrollmentContext returns an opaque local key slot and whether it is already
// registered. It does not disclose a stored key ID or any session identifiers.
// The caller fences the live session for this read.
func (r PlayInstallationRegistry) EnrollmentContext(ctx context.Context, actor PlayInstallationSession,
	status *AndroidAttestationStatus, now time.Time) ([32]byte, bool, error) {
	var slot [32]byte
	var registered bool
	if !r.matches(actor) || now.IsZero() {
		return slot, false, ErrPurchaseBinding
	}
	if err := status.check(nil, now); err != nil {
		return slot, false, err
	}
	v := r.Verifier.play
	err := transaction(ctx, r.Journal.db, func(tx *sql.Tx) error {
		if err := r.requireApproval(ctx, tx); err != nil {
			return err
		}
		blocked, err := ownerFenced(ctx, tx, actor.Owner)
		if err != nil {
			return err
		}
		if blocked {
			return ErrPurchaseBinding
		}
		key, err := billingPrivacyKey(ctx, tx)
		if err != nil {
			return err
		}
		defer clear(key)
		digest := hmac.New(sha256.New, key)
		_, _ = digest.Write([]byte("mychef/play-installation-slot/v1\x00" + actor.Owner + actor.Family))
		_, _ = digest.Write(v.cfg.Scope[:])
		_, _ = digest.Write(v.authorityDigest[:])
		digest.Sum(slot[:0])
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_play_installation_keys
 WHERE incarnation=? AND family=? AND environment='production' AND scope=? AND authority=?)`,
			actor.Owner, actor.Family, v.cfg.Scope[:], v.authorityDigest[:]).Scan(&registered)
	})
	if err != nil {
		return [32]byte{}, false, err
	}
	return slot, registered, nil
}

// ConfirmEnrollment checks one locally retained key after a lost response.
// The caller fences the live session. This read supplies no purchase authority.
func (r PlayInstallationRegistry) ConfirmEnrollment(ctx context.Context, actor PlayInstallationSession, keyID [32]byte,
	status *AndroidAttestationStatus, now time.Time) error {
	if !r.matches(actor) || keyID == ([32]byte{}) || now.IsZero() {
		return ErrPurchaseBinding
	}
	return transaction(ctx, r.Journal.db, func(tx *sql.Tx) error {
		if err := r.requireApproval(ctx, tx); err != nil {
			return err
		}
		key, err := r.Journal.playInstallation(ctx, tx, actor.Owner, actor.Family, Production, r.Verifier.play, now)
		if err != nil {
			return err
		}
		if key.ID() != keyID {
			return ErrPurchaseBinding
		}
		return status.check(key.serials, now)
	})
}

func (r PlayInstallationRegistry) requireApproval(ctx context.Context, db reader) error {
	scope := r.Verifier.play.cfg.Scope
	var allowed bool
	err := db.QueryRowContext(ctx, `SELECT `+currentGenerationSQL+`=? AND `+approvedPublicCheckoutGate,
		r.Journal.generation, r.Revision, scope[:], r.Journal.generation).Scan(&allowed)
	if err == nil && !allowed {
		return ErrUnresolved
	}
	return err
}

func (j *Journal) playInstallation(ctx context.Context, db reader, owner, family string, environment Environment,
	v *PlayIntegrityVerifier, now time.Time) (AndroidInstallation, error) {
	var id, point []byte
	var serialList string
	var issued, expires int64
	err := db.QueryRowContext(ctx, `SELECT key_id,public_key,serials,issued_ns,expires_ns FROM billing_play_installation_keys k
 WHERE incarnation=? AND family=? AND environment=? AND scope=? AND authority=? AND issued_ns<=? AND expires_ns>?
 AND `+currentGenerationSQL+`=?
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=k.incarnation AND d.state!='cancelled')`,
		owner, family, environment, v.cfg.Scope[:], v.authorityDigest[:], timeNS(now), timeNS(now), j.generation).
		Scan(&id, &point, &serialList, &issued, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return AndroidInstallation{}, ErrPurchaseBinding
	}
	if err != nil {
		return AndroidInstallation{}, err
	}
	if len(id) != sha256.Size || len(point) > 128 || len(serialList) > 512 || sha256.Sum256(point) != ([sha256.Size]byte)(id) {
		return AndroidInstallation{}, ErrStoreUnavailable
	}
	parsed, err := x509.ParsePKIXPublicKey(point)
	key, ok := parsed.(*ecdsa.PublicKey)
	var serials []string
	if err != nil || !ok || key.Curve != elliptic.P256() || json.Unmarshal([]byte(serialList), &serials) != nil ||
		len(serials) == 0 || len(serials) > 8 {
		return AndroidInstallation{}, ErrStoreUnavailable
	}
	for _, serial := range serials {
		if !androidAttestationSerial.MatchString(serial) {
			return AndroidInstallation{}, ErrStoreUnavailable
		}
	}
	return AndroidInstallation{id: [sha256.Size]byte(id), scope: v.cfg.Scope, authority: v.authorityDigest,
		key: key, serials: serials, checked: time.Unix(0, issued), expires: time.Unix(0, expires)}, nil
}
