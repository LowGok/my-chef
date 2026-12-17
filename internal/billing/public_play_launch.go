package billing

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strconv"
	"time"
)

const publicPlayLaunchSchema = `
CREATE TABLE IF NOT EXISTS billing_public_play_launch_challenges(
 attempt TEXT PRIMARY KEY NOT NULL REFERENCES billing_attempts(id) ON DELETE CASCADE,
 context_digest BLOB NOT NULL CHECK(length(context_digest)=32),
 request_digest BLOB NOT NULL CHECK(length(request_digest)=32),
 issued_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL CHECK(expires_ns>issued_ns)
) STRICT;
CREATE TABLE IF NOT EXISTS billing_public_play_permits(
 attempt TEXT PRIMARY KEY NOT NULL REFERENCES billing_attempts(id) ON DELETE CASCADE,
 installation BLOB NOT NULL CHECK(length(installation)=32),
 authority BLOB NOT NULL CHECK(length(authority)=32),
 permit_digest BLOB NOT NULL CHECK(length(permit_digest)=32),
 issued_ns INTEGER NOT NULL
) STRICT;
`

// This is the time to obtain an Integrity verdict, before requesting a launch.
// The native launch permit's five-second window is a separate control.
const playLaunchChallengeLifetime = 2 * time.Minute

// PublicPlayLaunchRequest carries server-selected authority. Session is the
// digest of the authenticated native session, not a value supplied by the app.
type PublicPlayLaunchRequest struct {
	Attempt       Attempt
	Offer         Offer
	Owner, Family string
	Session       [sha256.Size]byte
	installation  [sha256.Size]byte
	Revision      int64
	Scope         [sha256.Size]byte
}

type PlayLaunchChallenge struct {
	RequestHash string    `json:"requestHash"`
	ProofDigest string    `json:"proofDigest"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

func (r PublicPlayLaunchRequest) matches(v *PlayIntegrityVerifier) bool {
	return v != nil && r.Offer.Store == Play && r.Offer.App == v.cfg.Package &&
		r.Session != ([sha256.Size]byte{}) && r.Scope == v.cfg.Scope && r.Revision > 0
}

func (r PublicPlayLaunchRequest) proof(challenge [32]byte) PlayInstallationProof {
	return PlayInstallationProof{Action: PlayInstallationLaunch, Installation: r.installation, Scope: r.Scope, Challenge: challenge,
		Session: r.Session, Owner: r.Owner, Family: r.Family, Attempt: r.Attempt.ID, Binding: r.Attempt.Binding,
		Environment: r.Offer.Environment, Product: r.Offer.Product, BasePlan: r.Offer.BasePlan, Interval: r.Offer.Interval}
}

func (r PublicPlayLaunchRequest) contextDigest(v *PlayIntegrityVerifier) [sha256.Size]byte {
	values := []string{"mychef/play-integrity/checkout/v1", "public-app", "launch",
		r.Attempt.ID, r.Attempt.Binding, r.Owner, r.Family, string(r.Session[:]),
		string(r.Offer.Environment), string(r.Offer.Store), r.Offer.App, r.Offer.Product, r.Offer.BasePlan,
		string(r.Offer.Interval), strconv.FormatInt(r.Revision, 10), string(r.Scope[:]),
		string(v.authorityDigest[:]), string(r.installation[:])}
	var serialized []byte
	for _, field := range values {
		serialized = binary.BigEndian.AppendUint32(serialized, uint32(len(field)))
		serialized = append(serialized, field...)
	}
	digest := sha256.Sum256(serialized)
	clear(serialized)
	return digest
}

type PublicPlayPreparation struct {
	AttemptID          string   `json:"attemptId"`
	Binding            string   `json:"binding"`
	Scope              string   `json:"scope"`
	Product            string   `json:"product"`
	BasePlan           string   `json:"basePlan"`
	Interval           Interval `json:"interval"`
	PriceMicros        int64    `json:"priceMicros"`
	CloudProjectNumber string   `json:"cloudProjectNumber,omitempty"`
	PlayLaunchChallenge
}

type PublicPlayOfferTerms struct {
	Interval    Interval `json:"interval"`
	PriceMicros int64    `json:"priceMicros"`
}

func playOfferTerms(interval Interval) PublicPlayOfferTerms {
	price := int64(playMonthlyEUR)
	if interval == Annual {
		price = playAnnualEUR
	}
	return PublicPlayOfferTerms{Interval: interval, PriceMicros: price * 10_000}
}

// PublicPlayOffers reads the approved terms without reserving or granting
// anything. The launch path still checks the exact active decision and offer.
func (j *Journal) PublicPlayOffers(ctx context.Context, owner string, revision int64, v *PlayIntegrityVerifier, now time.Time) ([]PublicPlayOfferTerms, error) {
	if v == nil || j.generation == "" {
		return nil, ErrUnresolved
	}
	if err := j.checkPublicOfferAvailability(ctx, owner, revision, v.cfg.Scope, now); err != nil {
		return nil, err
	}
	return []PublicPlayOfferTerms{playOfferTerms(Monthly), playOfferTerms(Annual)}, nil
}

// PreparePublicPlayCheckout creates the reservation and its request hash in
// one journal transaction. The caller supplies authority from the live session.
func (j *Journal) PreparePublicPlayCheckout(ctx context.Context, owner, family string, session [sha256.Size]byte,
	offer Offer, revision int64, v *PlayIntegrityVerifier, now time.Time) (PublicPlayPreparation, error) {
	if v == nil {
		return PublicPlayPreparation{}, ErrPurchaseBinding
	}
	r := PublicPlayLaunchRequest{Owner: owner, Family: family, Session: session, Offer: offer, Revision: revision, Scope: v.cfg.Scope}
	if !r.matches(v) {
		return PublicPlayPreparation{}, ErrPurchaseBinding
	}
	var result PublicPlayPreparation
	_, err := j.reservePublicCheckout(ctx, owner, family, offer, revision, r.Scope, now, func(tx *sql.Tx, attempt Attempt) error {
		r.Attempt = attempt
		challenge, err := j.issuePublicPlayLaunchChallenge(ctx, tx, r, v, now)
		result = PublicPlayPreparation{AttemptID: attempt.ID, Binding: attempt.Binding,
			Scope: base64.RawURLEncoding.EncodeToString(r.Scope[:]), Product: offer.Product, BasePlan: offer.BasePlan,
			Interval: offer.Interval, PriceMicros: playOfferTerms(offer.Interval).PriceMicros, PlayLaunchChallenge: challenge}
		return err
	})
	if err != nil {
		return PublicPlayPreparation{}, err
	}
	return result, nil
}

// PreparedPublicPlayLaunch resolves the original reservation from trusted
// journal state. The device supplies only the opaque attempt identifier.
func (j *Journal) PreparedPublicPlayLaunch(ctx context.Context, actor PlayInstallationSession, attemptID string,
	revision int64, verifier *PlayIntegrityVerifier, at time.Time) (PublicPlayLaunchRequest, error) {
	if verifier == nil || !playInstallationUUID.MatchString(attemptID) || !validOwner(actor.Owner) || !validOwner(actor.Family) ||
		actor.Access == ([32]byte{}) || j.generation == "" || revision <= 0 || at.IsZero() {
		return PublicPlayLaunchRequest{}, ErrPurchaseBinding
	}
	result := PublicPlayLaunchRequest{Owner: actor.Owner, Family: actor.Family, Session: actor.Access,
		Revision: revision, Scope: verifier.cfg.Scope, Attempt: Attempt{ID: attemptID, Store: Play, Environment: Production},
		Offer: Offer{Store: Play, Environment: Production, App: verifier.cfg.Package}}
	err := j.db.QueryRowContext(ctx, `SELECT a.binding,a.interval,p.product,p.base_plan FROM billing_attempts a
 JOIN billing_public_checkout_attempts p ON p.attempt=a.id
 WHERE a.id=? AND a.incarnation=? AND a.family=? AND a.environment='production' AND a.store='play'
 AND a.state='reserved' AND a.expires_ns>? AND `+currentGenerationSQL+`=? AND `+approvedPublicCheckoutGate+`
 AND p.revision=? AND p.scope=? AND p.app=?
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=a.incarnation AND d.state!='cancelled')`,
		attemptID, actor.Owner, publicCheckoutFamilyPrefix+actor.Family, timeNS(at), j.generation,
		revision, result.Scope[:], j.generation, revision, result.Scope[:], result.Offer.App).
		Scan(&result.Attempt.Binding, &result.Attempt.Interval, &result.Offer.Product, &result.Offer.BasePlan)
	if errors.Is(err, sql.ErrNoRows) {
		return PublicPlayLaunchRequest{}, ErrUnresolved
	}
	if err != nil {
		return PublicPlayLaunchRequest{}, err
	}
	result.Offer.Interval = result.Attempt.Interval
	return result, nil
}

func (j *Journal) IssuePublicPlayLaunchChallenge(ctx context.Context, r PublicPlayLaunchRequest, v *PlayIntegrityVerifier, now time.Time) (PlayLaunchChallenge, error) {
	if !r.matches(v) {
		return PlayLaunchChallenge{}, ErrPurchaseBinding
	}
	var result PlayLaunchChallenge
	err := transaction(ctx, j.db, func(tx *sql.Tx) error {
		var err error
		result, err = j.issuePublicPlayLaunchChallenge(ctx, tx, r, v, now)
		return err
	})
	if err != nil {
		return PlayLaunchChallenge{}, err
	}
	return result, nil
}

func (j *Journal) issuePublicPlayLaunchChallenge(ctx context.Context, tx *sql.Tx, r PublicPlayLaunchRequest,
	v *PlayIntegrityVerifier, now time.Time) (PlayLaunchChallenge, error) {
	install, err := j.playInstallation(ctx, tx, r.Owner, r.Family, r.Offer.Environment, v, now)
	if err != nil {
		return PlayLaunchChallenge{}, err
	}
	r.installation = install.ID()
	args, err := j.publicCheckoutArgs(r.Owner, r.Family, r.Attempt, r.Offer, r.Revision, r.Scope, now)
	if err != nil {
		return PlayLaunchChallenge{}, err
	}
	var reservationExpires int64
	err = tx.QueryRowContext(ctx, `SELECT expires_ns FROM billing_attempts`+publicCheckoutLaunchEligible, args...).Scan(&reservationExpires)
	if errors.Is(err, sql.ErrNoRows) {
		return PlayLaunchChallenge{}, ErrUnresolved
	}
	if err != nil {
		return PlayLaunchChallenge{}, err
	}
	contextDigest := r.contextDigest(v)
	var input [2 * sha256.Size]byte
	copy(input[:sha256.Size], contextDigest[:])
	if _, err := rand.Read(input[sha256.Size:]); err != nil {
		return PlayLaunchChallenge{}, err
	}
	requestDigest := sha256.Sum256(input[:])
	clear(input[:])
	expires := now.Add(playLaunchChallengeLifetime)
	if reservationEnd := time.Unix(0, reservationExpires); reservationEnd.Before(expires) {
		expires = reservationEnd
	}
	payload, err := r.proof(requestDigest).signingPayload()
	if err != nil {
		return PlayLaunchChallenge{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO billing_public_play_launch_challenges(attempt,context_digest,request_digest,issued_ns,expires_ns)
 VALUES(?,?,?,?,?) ON CONFLICT(attempt) DO UPDATE SET
 context_digest=excluded.context_digest,request_digest=excluded.request_digest,issued_ns=excluded.issued_ns,expires_ns=excluded.expires_ns`,
		r.Attempt.ID, contextDigest[:], requestDigest[:], timeNS(now), timeNS(expires))
	if err != nil {
		return PlayLaunchChallenge{}, err
	}
	return PlayLaunchChallenge{RequestHash: base64.RawURLEncoding.EncodeToString(requestDigest[:]),
		ProofDigest: base64.RawURLEncoding.EncodeToString(payload[:]), ExpiresAt: expires.UTC()}, nil
}

const publicPlayLaunchChallengeEligible = `attempt=? AND context_digest=? AND request_digest=? AND issued_ns<=? AND expires_ns>?`

const playPublicPermitMillis = 5000

type PublicPlayGrant struct {
	Permit string `json:"permit"`
	Millis int    `json:"millis"`
}

// AuthorizePublicPlayLaunch verifies both Play Integrity and possession of the
// original enrolled device key before issuing one durable launch permit.
// Its provider context must fence the live app session through request send.
// The production journal's immediate transaction holds the checkout gate for
// that same bounded send and is released before reading the provider response.
func (j *Journal) AuthorizePublicPlayLaunch(ctx context.Context, r PublicPlayLaunchRequest, requestHash, token string,
	signature []byte, verifier *AndroidKeyAttestationVerifier, status *AndroidAttestationStatus,
	withLiveSession func(func() error) error, clock func() time.Time) (PublicPlayGrant, error) {
	beginSubmission, _ := ctx.Value(providerSubmissionKey{}).(providerSubmission)
	if verifier == nil || !r.matches(verifier.play) || beginSubmission == nil || withLiveSession == nil ||
		len(requestHash) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return PublicPlayGrant{}, ErrPurchaseBinding
	}
	v := verifier.play
	requestDigest, ok := decodePlayIntegrityDigest(requestHash)
	if !ok {
		return PublicPlayGrant{}, ErrPurchaseBinding
	}
	if clock == nil {
		clock = time.Now
	}
	at := clock()
	key, err := j.playInstallation(ctx, j.db, r.Owner, r.Family, r.Offer.Environment, v, at)
	if err != nil {
		return PublicPlayGrant{}, err
	}
	r.installation = key.ID()
	contextDigest := r.contextDigest(v)
	challengeArgs := func(at time.Time) []any {
		return []any{r.Attempt.ID, contextDigest[:], requestDigest[:], timeNS(at), timeNS(at)}
	}
	lookup := func(ctx context.Context, db reader, at time.Time) (int64, int64, error) {
		reservationArgs, err := j.publicCheckoutArgs(r.Owner, r.Family, r.Attempt, r.Offer, r.Revision, r.Scope, at)
		if err != nil {
			return 0, 0, err
		}
		var issued, expires int64
		err = db.QueryRowContext(ctx, `SELECT issued_ns,expires_ns FROM billing_public_play_launch_challenges WHERE `+
			publicPlayLaunchChallengeEligible+` AND EXISTS(SELECT 1 FROM billing_attempts`+publicCheckoutLaunchEligible+`)`,
			append(challengeArgs(at), reservationArgs...)...).Scan(&issued, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrUnresolved
		}
		return issued, expires, err
	}
	issued, expires, err := lookup(ctx, j.db, at)
	if err != nil {
		return PublicPlayGrant{}, err
	}
	if err := verifier.VerifyProof(key, r.proof(requestDigest), signature, status, at); err != nil {
		return PublicPlayGrant{}, err
	}
	submission := WithProviderSubmission(ctx, func(ctx context.Context) (func(), error) {
		release, err := beginSubmission(ctx)
		if err != nil {
			return nil, err
		}
		if release == nil {
			return nil, ErrStoreUnavailable
		}
		conn, err := j.db.Conn(ctx)
		if err != nil {
			release()
			return nil, err
		}
		// Cancellation must not release the journal writer while the HTTP
		// submission is closing its socket. The sender calls finish once the
		// body is sent or the failed connection has been closed.
		tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
		if err != nil {
			_ = conn.Close()
			release()
			return nil, err
		}
		finish := func() {
			_ = tx.Rollback()
			_ = conn.Close()
			release()
		}
		at := clock()
		currentIssued, currentExpires, err := lookup(ctx, tx, at)
		if err != nil || currentIssued != issued || currentExpires != expires {
			finish()
			return nil, ErrUnresolved
		}
		current, err := j.playInstallation(ctx, tx, r.Owner, r.Family, r.Offer.Environment, v, at)
		if err != nil || current.ID() != r.installation {
			finish()
			return nil, ErrPurchaseBinding
		}
		if err := status.check(current.serials, at); err != nil {
			finish()
			return nil, err
		}
		return finish, nil
	})
	if err := v.verifyLaunch(submission, token, requestHash, time.Unix(0, issued), time.Unix(0, expires), clock); err != nil {
		return PublicPlayGrant{}, err
	}
	var permit [sha256.Size]byte
	if _, err := rand.Read(permit[:]); err != nil {
		return PublicPlayGrant{}, err
	}
	permitDigest := sha256.Sum256(permit[:])
	committed := false
	err = withLiveSession(func() error {
		err := transaction(ctx, j.db, func(tx *sql.Tx) error {
			at := clock()
			if err := status.check(key.serials, at); err != nil {
				return err
			}
			current, err := j.playInstallation(ctx, tx, r.Owner, r.Family, r.Offer.Environment, v, at)
			if err != nil {
				return err
			}
			if current.ID() != r.installation {
				return ErrPurchaseBinding
			}
			if err := transition(ctx, tx, `DELETE FROM billing_public_play_launch_challenges WHERE `+publicPlayLaunchChallengeEligible,
				challengeArgs(at)...); err != nil {
				return err
			}
			if err := j.authorizePublicCheckout(ctx, tx, r.Owner, r.Family, r.Attempt, r.Offer, r.Revision, r.Scope, at); err != nil {
				return err
			}
			return transition(ctx, tx, `INSERT INTO billing_public_play_permits(attempt,installation,authority,permit_digest,issued_ns)
 VALUES(?,?,?,?,?)`, r.Attempt.ID, r.installation[:], v.authorityDigest[:], permitDigest[:], timeNS(at))
		})
		committed = err == nil
		return err
	})
	if err != nil {
		return PublicPlayGrant{}, err
	}
	if !committed {
		return PublicPlayGrant{}, ErrUnresolved
	}
	return PublicPlayGrant{Permit: hex.EncodeToString(permit[:]), Millis: playPublicPermitMillis}, nil
}
