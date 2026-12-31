package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/LowGok/my-chef/internal/store"
)

var ErrPublicReviewerPermit = errors.New("public reviewer permit was not accepted")

// PublicReviewerPermit is accepted only by the owner-only operator socket.
// A zero cutoff withdraws the current permit.
type PublicReviewerPermit struct {
	Instance         string `json:"instance"`
	ExpectedRevision int64  `json:"expectedRevision"`
	ClosesAtUnix     int64  `json:"closesAtUnix"`
}

// PublicReviewerStatus omits the reviewer principal and session data.
type PublicReviewerStatus struct {
	Instance     string `json:"instance"`
	Revision     int64  `json:"revision"`
	Active       bool   `json:"active"`
	ClosesAtUnix int64  `json:"closesAtUnix"`
}

// PublicReviewerControl applies the operator permit to the same process and
// sessions used by the Access-authenticated reviewer listener.
type PublicReviewerControl struct {
	mu       sync.Mutex
	store    *store.Store
	sessions publicReviewerSessions
	account  publicReviewerAccount
	instance string
	revision int64
}

func newPublicReviewerControl(s *store.Store, account publicReviewerAccount) *PublicReviewerControl {
	return &PublicReviewerControl{store: s, account: account, instance: rand.Text()}
}

func (c *PublicReviewerControl) Status() PublicReviewerStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status()
}

func (c *PublicReviewerControl) status() PublicReviewerStatus {
	policy, _ := c.sessions.snapshot()
	result := PublicReviewerStatus{Instance: c.instance, Revision: c.revision, Active: policy.active(time.Now())}
	if result.Active {
		result.ClosesAtUnix = policy.closesAt.Unix()
	}
	return result
}

func (c *PublicReviewerControl) Change(ctx context.Context, permit PublicReviewerPermit) (PublicReviewerStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if permit.Instance != c.instance || permit.ExpectedRevision != c.revision {
		return c.status(), ErrPublicReviewerPermit
	}
	if permit.ClosesAtUnix == 0 {
		c.sessions.close()
		c.revision++
		return c.status(), nil
	}
	cutoff := time.Unix(permit.ClosesAtUnix, 0).UTC()
	if !time.Now().Before(cutoff) || ctx.Err() != nil {
		return c.status(), ErrPublicReviewerPermit
	}
	c.store.PublicNativeIdentityWork.Lock()
	defer c.store.PublicNativeIdentityWork.Unlock()
	ordinary, err := c.store.PublicNativeIdentityPolicy(ctx)
	if err != nil || ordinary.Active || ordinary.SyncUntil > time.Now().Unix() {
		return c.status(), ErrPublicReviewerPermit
	}
	account := c.account
	profile, err := c.store.PublicReviewerProfile(ctx, account.id, account.incarnation, "", [sha256.Size]byte{})
	name, domain, present := strings.Cut(profile.Email, "@")
	if err != nil || !present || name == "" || domain != "reviewer.mychef.test" {
		return c.status(), ErrPublicReviewerPermit
	}
	account.email = profile.Email
	policy := publicReviewerPolicy{revision: c.revision + 1, closesAt: cutoff}
	if ctx.Err() != nil || !c.sessions.open(policy, account) {
		return c.status(), ErrPublicReviewerPermit
	}
	c.revision++
	return c.status(), nil
}

var ErrPublicOrdinaryPermit = errors.New("ordinary public permit was not accepted")

type PublicOrdinaryPermit struct {
	Instance         string `json:"instance"`
	ExpectedRevision int64  `json:"expectedRevision"`
	Active           bool   `json:"active"`
}

type PublicOrdinaryStatus struct {
	Instance string `json:"instance"`
	Revision int64  `json:"revision"`
	Active   bool   `json:"active"`
}

func (c *PublicReviewerControl) OrdinaryStatus(ctx context.Context) (PublicOrdinaryStatus, error) {
	policy, err := c.store.PublicNativeIdentityPolicy(ctx)
	if err != nil {
		return PublicOrdinaryStatus{}, err
	}
	return PublicOrdinaryStatus{Instance: c.instance, Revision: policy.Revision, Active: policy.Active}, nil
}

// ChangeOrdinary serializes both operator modes. The store holds its public
// work fence through the persisted transition, including mail dispatch cutoff.
func (c *PublicReviewerControl) ChangeOrdinary(ctx context.Context, permit PublicOrdinaryPermit) (PublicOrdinaryStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if permit.Instance != c.instance || permit.Active && c.status().Active {
		return PublicOrdinaryStatus{}, ErrPublicOrdinaryPermit
	}
	policy, err := c.store.SetPublicNativeIdentityPolicy(ctx, permit.ExpectedRevision, permit.Active, 0, time.Now())
	if err != nil {
		return PublicOrdinaryStatus{}, ErrPublicOrdinaryPermit
	}
	c.sessions.notifyOrdinaryChange()
	return PublicOrdinaryStatus{Instance: c.instance, Revision: policy.Revision, Active: policy.Active}, nil
}
