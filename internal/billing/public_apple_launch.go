package billing

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"regexp"
	"strconv"
	"time"
)

const publicAppleLaunchSchema = `
CREATE TABLE IF NOT EXISTS billing_public_apple_launch_challenges(
 attempt TEXT PRIMARY KEY NOT NULL REFERENCES billing_attempts(id) ON DELETE CASCADE,
 installation BLOB NOT NULL CHECK(length(installation)=32),
 digest BLOB NOT NULL CHECK(length(digest)=32),
 issued_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL CHECK(expires_ns>issued_ns)
) STRICT;
CREATE TABLE IF NOT EXISTS billing_public_apple_permits(
 attempt TEXT PRIMARY KEY NOT NULL REFERENCES billing_attempts(id) ON DELETE CASCADE,
 installation BLOB NOT NULL CHECK(length(installation)=32),
 authority BLOB NOT NULL CHECK(length(authority)=32),
 permit_digest BLOB NOT NULL CHECK(length(permit_digest)=32),
 issued_ns INTEGER NOT NULL
) STRICT;
`

const savePublicAppleLaunchChallengeSQL = `INSERT INTO billing_public_apple_launch_challenges(attempt,installation,digest,issued_ns,expires_ns)
 VALUES(?,?,?,?,?) ON CONFLICT(attempt) DO UPDATE SET installation=excluded.installation,digest=excluded.digest,
 issued_ns=excluded.issued_ns,expires_ns=excluded.expires_ns`

const consumePublicAppleLaunchChallengeSQL = `DELETE FROM billing_public_apple_launch_challenges
 WHERE attempt=? AND installation=? AND digest=? AND issued_ns<=? AND expires_ns>?`

const savePublicApplePermitSQL = `INSERT INTO billing_public_apple_permits(attempt,installation,authority,permit_digest,issued_ns)
 VALUES(?,?,?,?,?) ON CONFLICT(attempt) DO NOTHING`

const (
	applePublicChallengeLifetime = 2 * time.Minute
	applePublicPermitMillis      = 5000
)

var publicAppleAppID = regexp.MustCompile(`^[A-Z0-9]{10}\.dev\.mychef\.app$`)
var publicAppleAttestedVersion = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,2}$`)

// PublicAppleCheckout uses the approved App Store build on the shared journal.
// The separate journal gate must still match the approved release.
type PublicAppleCheckout struct {
	registry AppleCancellationRegistry
	revision int64
	scope    [sha256.Size]byte
}

func ValidatePublicAppleCheckoutBinding(appID, build string, revision int64, scope [sha256.Size]byte) error {
	if !publicAppleAppID.MatchString(appID) || len(build) > 64 || !publicAppleAttestedVersion.MatchString(build) ||
		revision <= 0 || scope == ([32]byte{}) {
		return ErrPurchaseBinding
	}
	return nil
}

func NewPublicAppleCheckout(journal *Journal, appID, build string, revision int64, scope [sha256.Size]byte) (*PublicAppleCheckout, error) {
	if journal == nil || journal.generation == "" {
		return nil, ErrPurchaseBinding
	}
	if err := ValidatePublicAppleCheckoutBinding(appID, build, revision, scope); err != nil {
		return nil, err
	}
	verifier, err := NewAppleEnrollmentVerifier(appID, AppleAttestBuildPolicy{Category: 4, Version: build}, false)
	if err != nil {
		return nil, err
	}
	return &PublicAppleCheckout{
		registry: AppleCancellationRegistry{Journal: journal, Environment: Production, Verifier: verifier},
		revision: revision, scope: scope,
	}, nil
}

// PublicAppleActor comes from the current verified ordinary iOS session.
type PublicAppleActor struct {
	Owner, Family string
	Access        [sha256.Size]byte
}

func (actor PublicAppleActor) valid() bool {
	return validOwner(actor.Owner) && validOwner(actor.Family) && actor.Access != ([sha256.Size]byte{})
}

type PublicApplePreparation struct {
	AttemptID string    `json:"attemptId"`
	Binding   string    `json:"binding"`
	Product   string    `json:"product"`
	Interval  Interval  `json:"interval"`
	Challenge string    `json:"challenge"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type PublicAppleGrant struct {
	Permit string `json:"permit"`
	Millis int    `json:"millis"`
}

type publicAppleLaunchClaim struct {
	attempt Attempt
	offer   Offer
	key     [sha256.Size]byte
}

// The signed challenge is also bound to the exact access credential, original
// offer, release revision and scoped attestation authority.
func (a *PublicAppleCheckout) challengeDigest(actor PublicAppleActor, claim publicAppleLaunchClaim,
	authority, nonce [sha256.Size]byte) [sha256.Size]byte {
	fields := []string{"mychef/public-apple-checkout/v1", actor.Owner, actor.Family, string(actor.Access[:]),
		claim.attempt.ID, claim.attempt.Binding, claim.offer.App, claim.offer.Product,
		string(claim.offer.Environment), string(claim.offer.Interval), strconv.FormatInt(a.revision, 10),
		string(a.scope[:]), string(authority[:]), string(claim.key[:]), string(nonce[:])}
	var wire []byte
	for _, field := range fields {
		wire = binary.BigEndian.AppendUint32(wire, uint32(len(field)))
		wire = append(wire, field...)
	}
	return sha256.Sum256(wire)
}

// Prepare reserves one account-wide purchase and records its launch challenge
// atomically. offer is selected from the approved store catalog by the server.
func (a *PublicAppleCheckout) Prepare(ctx context.Context, actor PublicAppleActor, offer Offer, now time.Time) (PublicApplePreparation, error) {
	if !actor.valid() || offer.Store != Apple || !validPublicCheckoutOffer(offer) || now.IsZero() {
		return PublicApplePreparation{}, ErrPurchaseBinding
	}
	authority, err := a.registry.scope(actor.Owner, actor.Family)
	if err != nil {
		return PublicApplePreparation{}, err
	}
	var nonce [sha256.Size]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return PublicApplePreparation{}, err
	}
	j := a.registry.Journal
	var result PublicApplePreparation
	_, err = j.reservePublicCheckout(ctx, actor.Owner, actor.Family, offer, a.revision, a.scope, now,
		func(tx *sql.Tx, attempt Attempt) error {
			key, err := a.registry.enrolledInstance(ctx, tx, actor.Owner, actor.Family)
			if err != nil {
				return err
			}
			var until int64
			if err := tx.QueryRowContext(ctx, `SELECT expires_ns FROM billing_attempts WHERE id=?`, attempt.ID).Scan(&until); err != nil {
				return err
			}
			expires := time.Unix(0, min(until, timeNS(now.Add(applePublicChallengeLifetime)))).UTC()
			digest := a.challengeDigest(actor, publicAppleLaunchClaim{attempt: attempt, offer: offer, key: key}, authority, nonce)
			_, err = tx.ExecContext(ctx, savePublicAppleLaunchChallengeSQL, attempt.ID, key[:], digest[:], timeNS(now), timeNS(expires))
			result = PublicApplePreparation{AttemptID: attempt.ID, Binding: attempt.Binding, Product: offer.Product,
				Interval: offer.Interval, Challenge: base64.RawURLEncoding.EncodeToString(nonce[:]), ExpiresAt: expires}
			return err
		})
	if err != nil {
		return PublicApplePreparation{}, err
	}
	return result, nil
}

func (a *PublicAppleCheckout) readLaunchClaim(ctx context.Context, actor PublicAppleActor, attemptID string,
	authority, nonce [sha256.Size]byte, now time.Time) (publicAppleLaunchClaim, error) {
	j := a.registry.Journal
	claim := publicAppleLaunchClaim{attempt: Attempt{ID: attemptID, Store: Apple, Environment: Production},
		offer: Offer{Store: Apple, Environment: Production, App: AppSandboxBundle}}
	var installation, savedDigest []byte
	err := j.db.QueryRowContext(ctx, `SELECT a.binding,a.interval,p.product,c.installation,c.digest FROM billing_attempts a
 JOIN billing_public_checkout_attempts p ON p.attempt=a.id
 JOIN billing_public_apple_launch_challenges c ON c.attempt=a.id
 WHERE a.id=? AND a.incarnation=? AND a.family=? AND a.environment='production' AND a.store='apple'
 AND a.state='reserved' AND a.expires_ns>? AND c.issued_ns<=? AND c.expires_ns>?
 AND `+currentGenerationSQL+`=? AND `+approvedPublicCheckoutGate+`
 AND p.revision=? AND p.scope=? AND p.app=? AND p.base_plan=''
 AND NOT EXISTS(SELECT 1 FROM lifecycle_deletions d WHERE d.incarnation=a.incarnation AND d.state!='cancelled')`,
		attemptID, actor.Owner, publicCheckoutFamilyPrefix+actor.Family, timeNS(now), timeNS(now), timeNS(now), j.generation,
		a.revision, a.scope[:], j.generation, a.revision, a.scope[:], claim.offer.App).
		Scan(&claim.attempt.Binding, &claim.attempt.Interval, &claim.offer.Product, &installation, &savedDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return publicAppleLaunchClaim{}, ErrUnresolved
	}
	if err != nil {
		return publicAppleLaunchClaim{}, err
	}
	claim.offer.Interval = claim.attempt.Interval
	if !validPublicCheckoutOffer(claim.offer) || len(installation) != sha256.Size || len(savedDigest) != sha256.Size {
		return publicAppleLaunchClaim{}, ErrPurchaseBinding
	}
	claim.key = [sha256.Size]byte(installation)
	if a.challengeDigest(actor, claim, authority, nonce) != [sha256.Size]byte(savedDigest) {
		return publicAppleLaunchClaim{}, ErrUnresolved
	}
	return claim, nil
}

// Authorize issues one short-lived permit. A lost response leaves the original
// purchase open for reconciliation. The app must apply its local deadline and
// durable pre-invocation marker before it calls StoreKit.
func (a *PublicAppleCheckout) Authorize(ctx context.Context, actor PublicAppleActor, attemptID string,
	nonce [sha256.Size]byte, proof []byte, withLiveSession func(func() error) error, clock func() time.Time) (PublicAppleGrant, error) {
	if !actor.valid() || !accountUUID.MatchString(attemptID) || nonce == ([sha256.Size]byte{}) || withLiveSession == nil {
		return PublicAppleGrant{}, ErrPurchaseBinding
	}
	if clock == nil {
		clock = time.Now
	}
	authority, err := a.registry.scope(actor.Owner, actor.Family)
	if err != nil {
		return PublicAppleGrant{}, err
	}
	claim, err := a.readLaunchClaim(ctx, actor, attemptID, authority, nonce, clock())
	if err != nil {
		return PublicAppleGrant{}, err
	}
	verifier := AppleCancellationVerifier{AppID: a.registry.Verifier.AppID, Build: a.registry.Verifier.Build, Keys: a.registry}
	proofClaim := NativeCancellation{Attempt: claim.attempt, Owner: actor.Owner, Family: actor.Family,
		AppInstance: claim.key, Challenge: nonce}
	if err := verifier.VerifyLaunch(ctx, proofClaim, proof); err != nil {
		return PublicAppleGrant{}, err
	}
	var permit [sha256.Size]byte
	if _, err := rand.Read(permit[:]); err != nil {
		return PublicAppleGrant{}, err
	}
	digest := a.challengeDigest(actor, claim, authority, nonce)
	permitDigest := a.permitDigest(actor, permit)
	j := a.registry.Journal
	committed := false
	err = withLiveSession(func() error {
		err := transaction(ctx, j.db, func(tx *sql.Tx) error {
			at := clock()
			if err := j.authorizePublicCheckout(ctx, tx, actor.Owner, actor.Family,
				claim.attempt, claim.offer, a.revision, a.scope, at); err != nil {
				return err
			}
			key, err := a.registry.enrolledInstance(ctx, tx, actor.Owner, actor.Family)
			if err != nil {
				return err
			}
			if key != claim.key {
				return ErrUnresolved
			}
			if err := transition(ctx, tx, consumePublicAppleLaunchChallengeSQL,
				attemptID, claim.key[:], digest[:], timeNS(at), timeNS(at)); err != nil {
				return err
			}
			return transition(ctx, tx, savePublicApplePermitSQL, attemptID, claim.key[:], authority[:], permitDigest[:], timeNS(at))
		})
		committed = err == nil
		return err
	})
	if err != nil {
		return PublicAppleGrant{}, err
	}
	if !committed {
		return PublicAppleGrant{}, ErrUnresolved
	}
	return PublicAppleGrant{Permit: base64.RawURLEncoding.EncodeToString(permit[:]), Millis: applePublicPermitMillis}, nil
}

type PublicAppleOffer struct {
	Interval    Interval `json:"interval"`
	Product     string   `json:"product"`
	PriceMicros int64    `json:"priceMicros"`
}

// Offers reports only the exact configured new checkout terms on an admitted
// ordinary iOS session. Both intervals must be present in the approved catalog.
func (a *PublicAppleCheckout) Offers(ctx context.Context, actor PublicAppleActor, approved []Offer, now time.Time) ([]PublicAppleOffer, error) {
	if !actor.valid() || len(approved) != 2 {
		return nil, ErrPurchaseBinding
	}
	var offers [2]PublicAppleOffer
	for _, offer := range approved {
		if offer.Store != Apple || !validPublicCheckoutOffer(offer) {
			return nil, ErrPurchaseBinding
		}
		index := 0
		if offer.Interval == Annual {
			index = 1
		}
		if offers[index].Product != "" {
			return nil, ErrPurchaseBinding
		}
		offers[index] = PublicAppleOffer{Interval: offer.Interval, Product: offer.Product,
			PriceMicros: newApplePurchasePriceMilliunits(offer.Interval) * 1000}
	}
	if offers[0].Product == offers[1].Product {
		return nil, ErrPurchaseBinding
	}
	if err := a.registry.Journal.checkPublicOfferAvailability(ctx, actor.Owner, a.revision, a.scope, now); err != nil {
		return nil, err
	}
	return offers[:], nil
}
