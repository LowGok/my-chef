package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/LowGok/my-chef/internal/store"
	"gorm.io/gorm"
)

const nativeAccessTTL = 5 * time.Minute
const nativeRefreshLimit = 10000

type NativeTokens struct {
	AccessToken        string `json:"accessToken"`
	RefreshToken       string `json:"refreshToken"`
	AccessExpiresUnix  int64  `json:"accessExpiresUnix"`
	SessionExpiresUnix int64  `json:"sessionExpiresUnix"`
}

type NativeSession struct {
	IdentityLane     string
	IdentityRevision int64
	Session          store.Session
	FamilyID         string
	Platform         string
}

func nativePlatform(platform string) bool { return platform == "ios" || platform == "android" }

func nativeSecret(bytes int) (string, error) {
	value := make([]byte, bytes)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}

func nativeToken(token string) bool {
	if len(token) != 64 {
		return false
	}
	_, err := hex.DecodeString(token)
	return err == nil
}

// NativeStart creates anonymous authority only. Platform metadata grants no rights.
func (m *Manager) NativeStart(ctx context.Context, platform string) (NativeTokens, error) {
	if !nativePlatform(platform) || !validNativeIdentity(nativeIdentity(ctx)) {
		return NativeTokens{}, ErrInput
	}
	if p, ok := identityPolicy(ctx); ok && p.until != 0 {
		return NativeTokens{}, ErrSession
	}
	now := time.Now().UTC()
	_, anchor, err := newSession(nil, now)
	if err != nil {
		return NativeTokens{}, err
	}
	var result NativeTokens
	err = m.Store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("expires_unix <= ?", now.Unix()).Delete(&store.Session{}).Error; err != nil {
			return err
		}
		if err := tx.Create(&anchor).Error; err != nil {
			return err
		}
		result, err = nativeBind(ctx, tx, anchor, platform, nativeIdentity(ctx), now)
		return err
	})
	return result, err
}

// NativeBind adopts a freshly issued browser-session result inside the server.
// It never exchanges an arbitrary bearer or accepts a client-supplied account.
func (m *Manager) NativeBind(ctx context.Context, token, platform, previousFamily string) (NativeTokens, error) {
	if !nativePlatform(platform) || !nativeToken(token) || !validNativeIdentity(nativeIdentity(ctx)) {
		return NativeTokens{}, ErrInput
	}
	var result NativeTokens
	err := m.Store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		var anchor store.Session
		err := tx.Where(`hash=? AND expires_unix>? AND public_browser_revision IS NULL AND
NOT EXISTS (SELECT 1 FROM native_accesses a WHERE a.hash=sessions.hash) AND
NOT EXISTS (SELECT 1 FROM native_families f WHERE f.anchor_hash=sessions.hash)`, Hash(token), now.Unix()).Take(&anchor).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrSession
		}
		if err != nil {
			return err
		}
		if previousFamily != "" {
			if err := tx.Where("id=? AND identity_lane=?", previousFamily, nativeIdentity(ctx)).Delete(&store.NativeFamily{}).Error; err != nil {
				return err
			}
		}
		result, err = nativeBind(ctx, tx, anchor, platform, nativeIdentity(ctx), now)
		return err
	})
	return result, err
}

func nativeBind(ctx context.Context, tx *gorm.DB, anchor store.Session, platform, lane string, now time.Time) (NativeTokens, error) {
	if err := requirePublicNativePolicy(ctx, tx); err != nil {
		return NativeTokens{}, err
	}
	id, err := nativeSecret(16)
	if err != nil {
		return NativeTokens{}, err
	}
	policy, _ := identityPolicy(ctx)
	if policy.until != 0 {
		return NativeTokens{}, ErrSession
	}
	family := store.NativeFamily{IdentityRevision: policy.revision, IdentityLane: lane, ID: id, AnchorHash: anchor.Hash, Platform: platform, ExpiresUnix: anchor.ExpiresUnix}
	if err := tx.Create(&family).Error; err != nil {
		return NativeTokens{}, err
	}
	return nativeIssue(ctx, tx, family, anchor.UserID, now)
}

func nativeIssue(ctx context.Context, tx *gorm.DB, family store.NativeFamily, userID *int64, now time.Time) (NativeTokens, error) {
	if err := requireAppUser(tx, userID); err != nil {
		return NativeTokens{}, err
	}
	access, err := nativeSecret(32)
	if err != nil {
		return NativeTokens{}, err
	}
	refresh, err := nativeSecret(32)
	if err != nil {
		return NativeTokens{}, err
	}
	expires := min(now.Add(nativeAccessTTL).Unix(), family.ExpiresUnix)
	sessionExpires := family.ExpiresUnix
	if p, ok := identityPolicy(ctx); ok && p.until != 0 {
		expires = min(expires, p.until)
		sessionExpires = min(sessionExpires, p.until)
	}
	// Existing sensitive transactions recheck this short-lived actor row.
	session := store.Session{Hash: Hash(access), UserID: userID, ExpiresUnix: expires}
	if err := tx.Create(&session).Error; err != nil {
		return NativeTokens{}, err
	}
	if err := tx.Create(&store.NativeAccess{Hash: session.Hash, FamilyID: family.ID}).Error; err != nil {
		return NativeTokens{}, err
	}
	if err := tx.Create(&store.NativeRefresh{Hash: Hash(refresh), FamilyID: family.ID}).Error; err != nil {
		return NativeTokens{}, err
	}
	return NativeTokens{AccessToken: access, RefreshToken: refresh, AccessExpiresUnix: expires, SessionExpiresUnix: sessionExpires}, nil
}

func (m *Manager) NativeLoad(ctx context.Context, token string) (NativeSession, error) {
	return loadNativeSession(ctx, m.Store.DB.WithContext(ctx), token)
}

func loadNativeSession(ctx context.Context, db *gorm.DB, token string) (NativeSession, error) {
	if !nativeToken(token) || !validNativeIdentity(nativeIdentity(ctx)) {
		return NativeSession{}, ErrSession
	}
	var row struct {
		store.Session
		FamilyID         string
		Platform         string
		IdentityLane     string
		IdentityRevision int64
	}
	err := db.Table("sessions s").Select("s.hash,s.user_id,s.expires_unix,a.family_id,f.platform,f.identity_lane,f.identity_revision").
		Joins("JOIN native_accesses a ON a.hash=s.hash").
		Joins("JOIN native_families f ON f.id=a.family_id").
		Joins("JOIN sessions root ON root.hash=f.anchor_hash").
		Where("f.identity_lane=? AND s.hash=? AND s.expires_unix>unixepoch() AND f.expires_unix>unixepoch() AND root.expires_unix>unixepoch() AND s.user_id IS root.user_id AND NOT EXISTS (SELECT 1 FROM users u WHERE u.user_id=s.user_id AND u.isNewsletterOnly=1)", nativeIdentity(ctx), Hash(token)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return NativeSession{}, ErrSession
	}
	if err != nil {
		return NativeSession{}, err
	}
	if p, checked := identityPolicy(ctx); checked && p.revision != row.IdentityRevision {
		return NativeSession{}, ErrNativeIdentityPolicy
	}
	if err := requirePublicNativePolicy(ctx, db); err != nil {
		return NativeSession{}, err
	}
	if !identityPermits(ctx, row.IdentityRevision, row.UserID) {
		return NativeSession{}, ErrSession
	}
	return NativeSession{IdentityRevision: row.IdentityRevision, IdentityLane: row.IdentityLane, Session: row.Session, FamilyID: row.FamilyID, Platform: row.Platform}, nil
}

// NativePurchaseSession is derived from the current access record and original
// verified account. Its access digest is specific to one token, even in a family.
type NativePurchaseSession struct {
	Owner, Family string
	AccessDigest  [sha256.Size]byte
	UserID        int64
}

// WithPublicNativePurchaseSession fences a local journal mutation against the
// application writer. The callback must not perform provider I/O.
func (m *Manager) WithPublicNativePurchaseSession(ctx context.Context, token, platform string, apply func(NativePurchaseSession) error) error {
	if !ordinaryNativePurchaseContext(ctx) {
		return ErrSession
	}
	return m.Store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		proof, err := livePublicNativePurchaseSession(ctx, tx, token, platform)
		if err != nil {
			return err
		}
		return apply(proof)
	})
}

// BeginPublicNativePurchaseSubmission holds the verified ordinary session at
// the shared app writer until the bounded sender finishes writing or closes.
// Calling release before that boundary would permit refresh or logout to race
// with a submission that has not sent any user material yet.
func (m *Manager) BeginPublicNativePurchaseSubmission(ctx context.Context, token, platform string,
	expected NativePurchaseSession) (func(), error) {
	if !ordinaryNativePurchaseContext(ctx) {
		return nil, ErrSession
	}
	conn, err := m.Store.SQL.Conn(ctx)
	if err != nil {
		return nil, err
	}
	// Use the original context for queries, but release this transaction only
	// once the sender has stopped writing to its socket.
	tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	release := func() {
		_ = tx.Rollback()
		_ = conn.Close()
	}
	db := m.Store.DB.WithContext(ctx)
	db.Statement.ConnPool = tx
	live, err := livePublicNativePurchaseSession(ctx, db, token, platform)
	if err != nil {
		release()
		return nil, err
	}
	if live != expected {
		release()
		return nil, ErrSession
	}
	return release, nil
}

func ordinaryNativePurchaseContext(ctx context.Context) bool {
	policy, ok := identityPolicy(ctx)
	return ok && policy.until == 0 && nativeIdentity(ctx) == store.PublicNativeLane
}

func livePublicNativePurchaseSession(ctx context.Context, tx *gorm.DB, token, platform string) (NativePurchaseSession, error) {
	live, err := loadNativeSession(ctx, tx, token)
	if err != nil {
		return NativePurchaseSession{}, err
	}
	if live.Platform != platform || live.Session.UserID == nil {
		return NativePurchaseSession{}, ErrSession
	}
	proof := NativePurchaseSession{Family: live.FamilyID, AccessDigest: sha256.Sum256([]byte(token)), UserID: *live.Session.UserID}
	err = tx.Raw(`SELECT a.incarnation FROM account_incarnations a JOIN users u ON u.user_id=a.user_id
 WHERE a.user_id=? AND u.email_verified_at>0 AND u.isNewsletterOnly=0`, *live.Session.UserID).Row().Scan(&proof.Owner)
	if errors.Is(err, sql.ErrNoRows) || err == nil && proof.Owner == "" {
		return NativePurchaseSession{}, ErrSession
	}
	return proof, err
}

func (m *Manager) NativeRefresh(ctx context.Context, token string) (NativeTokens, error) {
	if !nativeToken(token) || !validNativeIdentity(nativeIdentity(ctx)) {
		return NativeTokens{}, ErrSession
	}
	var result NativeTokens
	rejected := false
	policyRejected := false
	err := m.Store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		var credential store.NativeRefresh
		err := tx.Where("hash=?", Hash(token)).Take(&credential).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			rejected = true
			return nil
		}
		if err != nil {
			return err
		}
		var family store.NativeFamily
		if err := tx.Where("id=?", credential.FamilyID).Take(&family).Error; err != nil {
			return err
		}
		if family.IdentityLane != nativeIdentity(ctx) {
			rejected = true
			return nil
		}
		var anchor store.Session
		if err := tx.Where("hash=?", family.AnchorHash).Take(&anchor).Error; err != nil {
			return err
		}
		if p, checked := identityPolicy(ctx); checked && p.revision != family.IdentityRevision {
			policyRejected = true
			return nil
		}
		if err := requirePublicNativePolicy(ctx, tx); err != nil {
			return err
		}
		if !identityPermits(ctx, family.IdentityRevision, anchor.UserID) {
			rejected = true
			return nil
		}
		var count int64
		if err := tx.Model(&store.NativeRefresh{}).Where("family_id=?", family.ID).Count(&count).Error; err != nil {
			return err
		}
		if credential.ConsumedUnix != nil || family.ExpiresUnix <= now.Unix() || anchor.ExpiresUnix <= now.Unix() || count >= nativeRefreshLimit {
			rejected = true
			// Commit revocation before returning ErrSession; returning it here
			// would roll back the security action along with the transaction.
			return tx.Delete(&family).Error
		}
		if err := tx.Model(&credential).Update("consumed_unix", now.Unix()).Error; err != nil {
			return err
		}
		if err := tx.Where("family_id=?", family.ID).Delete(&store.NativeAccess{}).Error; err != nil {
			return err
		}
		result, err = nativeIssue(ctx, tx, family, anchor.UserID, now)
		return err
	})
	if err != nil {
		return NativeTokens{}, err
	}
	if policyRejected {
		return NativeTokens{}, ErrNativeIdentityPolicy
	}
	if rejected {
		return NativeTokens{}, ErrSession
	}
	return result, nil
}

func (m *Manager) NativeRevoke(ctx context.Context, familyID string) error {
	lane := nativeIdentity(ctx)
	db := m.Store.DB.WithContext(ctx)
	revoke := func(tx *gorm.DB) error {
		return tx.Where("id=? AND identity_lane=?", familyID, lane).Delete(&store.NativeFamily{}).Error
	}
	if lane != store.PublicNativeLane {
		return revoke(db)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if p, _ := identityPolicy(ctx); p.until != 0 {
			return ErrSession
		}
		if err := requirePublicNativePolicy(ctx, tx); err != nil {
			return err
		}
		return revoke(tx)
	})
}
