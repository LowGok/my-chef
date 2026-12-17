package auth

import (
	"context"
	"database/sql"
	"errors"

	"gorm.io/gorm"
)

// SubscriberAccount is the request-local result of subscriber reauthentication.
// It carries no session or native family authority.
type SubscriberAccount struct {
	user         int64
	incarnation  string
	emailKey     string
	credential   string
	loginNameKey []byte
}

func (a SubscriberAccount) Incarnation() string { return a.incarnation }

const subscriberAccountQuery = `SELECT a.incarnation
 FROM account_incarnations a JOIN users u ON u.user_id=a.user_id
 WHERE u.user_id=? AND u.email_key=? AND u.password=? AND u.email_verified_at>0 AND u.isNewsletterOnly=0`

func (m *Manager) VerifySubscriber(ctx context.Context, target LoginTarget, password string) (SubscriberAccount, error) {
	normalized, err := normalizePassword(password)
	if err != nil {
		return SubscriberAccount{}, ErrCredentials
	}
	u := target.user
	matched, _, err := comparePassword(ctx, u.Password, password, normalized)
	if err != nil {
		return SubscriberAccount{}, err
	}
	if !matched || !target.eligible || u.ID == 0 || u.EmailVerifiedAt == nil {
		return SubscriberAccount{}, ErrCredentials
	}
	proof := SubscriberAccount{user: u.ID, emailKey: u.EmailKey, credential: u.Password, loginNameKey: target.usernameKey}
	err = m.Store.SQL.QueryRowContext(ctx, subscriberAccountQuery, proof.user, proof.emailKey, proof.credential).Scan(&proof.incarnation)
	if errors.Is(err, sql.ErrNoRows) {
		return SubscriberAccount{}, ErrCredentials
	}
	return proof, err
}

// WithSubscriberAccount rechecks the verified credential and original owner
// under the application writer. Callers must do provider I/O beforehand.
func (m *Manager) WithSubscriberAccount(ctx context.Context, proof SubscriberAccount, apply func() error) error {
	return m.Store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var incarnation string
		err := tx.Raw(subscriberAccountQuery, proof.user, proof.emailKey, proof.credential).Row().Scan(&incarnation)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (proof.incarnation == "" || incarnation != proof.incarnation) {
			return ErrCredentials
		}
		if err != nil {
			return err
		}
		if proof.loginNameKey != nil {
			u, err := lookupLoginUsername(tx, proof.loginNameKey)
			if err != nil {
				return err
			}
			if u.ID != proof.user {
				return ErrCredentials
			}
		}
		return apply()
	})
}
