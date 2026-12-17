package store

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"

	"gorm.io/gorm"
)

type publicReviewerKey struct{}

type publicReviewerIdentity struct {
	owner       int64
	incarnation string
	email       string
	credential  [sha256.Size]byte
}

// WithPublicReviewerIdentity adds the account boundary for the narrow reviewer
// routes. Store methods recheck it in the transaction that reads or writes data.
func WithPublicReviewerIdentity(ctx context.Context, owner int64, incarnation, email string, credential [sha256.Size]byte) context.Context {
	return context.WithValue(ctx, publicReviewerKey{}, publicReviewerIdentity{owner: owner, incarnation: incarnation, email: email, credential: credential})
}

func (s *Store) CheckPublicReviewerIdentity(ctx context.Context, owner int64, incarnation, email string, credential [sha256.Size]byte) error {
	return publicReviewerAuthority(s.DB.WithContext(WithPublicReviewerIdentity(ctx, owner, incarnation, email, credential)), owner)
}

func (s *Store) PublicReviewerProfile(ctx context.Context, owner int64, incarnation, email string, credential [sha256.Size]byte) (Profile, error) {
	ctx = WithPublicReviewerIdentity(ctx, owner, incarnation, email, credential)
	var profile Profile
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := publicReviewerAuthority(tx, owner); err != nil {
			return err
		}
		var user User
		if err := tx.First(&user, owner).Error; err != nil {
			return err
		}
		profile = user.Profile()
		profile.AccountInstance = incarnation
		return nil
	})
	return profile, err
}

func publicReviewerAuthority(tx *gorm.DB, owner int64) error {
	reviewer, scoped := tx.Statement.Context.Value(publicReviewerKey{}).(publicReviewerIdentity)
	if !scoped {
		return nil
	}
	if owner <= 0 || reviewer.owner != owner || len(reviewer.incarnation) != 32 {
		return ErrAccountAccess
	}
	var passwordHash string
	err := tx.Raw(`SELECT u.password FROM account_incarnations a JOIN users u ON a.user_id=u.user_id
WHERE u.user_id=? AND a.incarnation=? AND u.email_verified_at IS NOT NULL AND u.isNewsletterOnly=0
AND (?='' OR u.email=?)`, owner, reviewer.incarnation, reviewer.email, reviewer.email).Row().Scan(&passwordHash)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAccountAccess
	}
	if err != nil {
		return err
	}
	if reviewer.credential != ([sha256.Size]byte{}) {
		current := sha256.Sum256([]byte(passwordHash))
		if subtle.ConstantTimeCompare(current[:], reviewer.credential[:]) != 1 {
			return ErrAccountAccess
		}
	}
	return nil
}
