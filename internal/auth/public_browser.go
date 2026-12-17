package auth

import (
	"context"
	"net/url"
	"strconv"

	"github.com/LowGok/my-chef/internal/store"
	"gorm.io/gorm"
)

const PublicBrowserOrigin = "https://mychef.dev"

type publicBrowserPolicyKey struct{}

// WithPublicBrowserPolicy carries the persisted revision selected by the
// authenticated ordinary browser ingress.
func WithPublicBrowserPolicy(ctx context.Context, revision int64) context.Context {
	return context.WithValue(ctx, publicBrowserPolicyKey{}, revision)
}

func browserRevision(ctx context.Context) (int64, bool) {
	revision, public := ctx.Value(publicBrowserPolicyKey{}).(int64)
	return revision, public
}

func browserPolicyScope(db *gorm.DB, ctx context.Context) *gorm.DB {
	revision, public := browserRevision(ctx)
	if !public {
		return db.Where("public_browser_revision IS NULL")
	}
	return db.Where("public_browser_revision = ? AND EXISTS (SELECT 1 FROM public_native_identity_policy p WHERE p.id=1 AND p.active=1 AND p.revision=?)", revision, revision)
}

func bindBrowserSession(tx *gorm.DB, session *store.Session) error {
	revision, public := browserRevision(tx.Statement.Context)
	if !public {
		return nil
	}
	allowed, err := store.PublicNativeIdentityAllowed(tx, revision, 0)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrNativeIdentityPolicy
	}
	session.PublicBrowserRevision = &revision
	return nil
}

func browserProofRevision(ctx context.Context) *int64 {
	revision, public := browserRevision(ctx)
	if !public {
		return nil
	}
	return &revision
}

func browserProofAllowed(tx *gorm.DB, revision *int64) (bool, error) {
	if revision == nil {
		return true, nil
	}
	return store.PublicNativeIdentityAllowed(tx, *revision, 0)
}

func browserProofBinding(binding string, revision *int64) string {
	if revision == nil {
		return binding
	}
	return binding + ":public-browser:" + strconv.FormatInt(*revision, 10)
}

func browserRatePurpose(ctx context.Context, purpose string) string {
	if _, public := browserRevision(ctx); public {
		return "public-browser/" + purpose
	}
	return purpose
}

func (s *SignUp) browserProofURL(path, token string, revision *int64) (string, error) {
	if revision == nil {
		return s.proofURL(path, token)
	}
	link, err := url.Parse(PublicBrowserOrigin)
	if err != nil {
		return "", err
	}
	link.Path, link.Fragment = path, token
	return link.String(), nil
}
