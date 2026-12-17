package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
)

// VerifyPublicReviewer checks a single approved synthetic account and current
// incarnation without upgrading its password or granting a normal session.
func (m *Manager) VerifyPublicReviewer(ctx context.Context, identifier, password string, approvedID int64, approvedIncarnation string, takeAttempt func() bool) ([sha256.Size]byte, error) {
	var empty [sha256.Size]byte
	normalized, err := normalizePassword(password)
	if err != nil {
		return empty, ErrCredentials
	}
	target, err := m.ResolveLogin(ctx, identifier)
	if err != nil {
		return empty, err
	}
	approved := approvedID > 0 && len(approvedIncarnation) == 32 && target.eligible &&
		target.user.ID == approvedID && target.user.EmailVerifiedAt != nil
	// Unrelated identifiers still get the dummy password check without spending
	// the approved account's budget.
	approved = approved && takeAttempt != nil && takeAttempt()
	hash := ""
	if approved {
		hash = target.user.Password
	}
	matched, _, err := comparePassword(ctx, hash, password, normalized)
	if err != nil {
		return empty, err
	}
	if !approved || !matched {
		return empty, ErrCredentials
	}

	var incarnation string
	err = m.Store.SQL.QueryRowContext(ctx, `SELECT a.incarnation
		FROM account_incarnations a JOIN users u ON u.user_id=a.user_id
		WHERE u.user_id=? AND u.password=? AND u.email_key=? AND u.email_verified_at IS NOT NULL AND u.isNewsletterOnly=0`,
		approvedID, hash, target.user.EmailKey).Scan(&incarnation)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && incarnation != approvedIncarnation) {
		return empty, ErrCredentials
	}
	if err != nil {
		return empty, err
	}
	return sha256.Sum256([]byte(hash)), nil
}
