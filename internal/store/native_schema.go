package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/LowGok/my-chef/migrations"
	"gorm.io/gorm"
)

// The native transport requires a live short-lived actor at the write itself,
// including mutations whose generated-recipe path predates personal recipes.
func nativeActorAuthority(tx *gorm.DB, owner int64, actors ...PersonalActor) error {
	for _, actor := range actors {
		if !actor.Native {
			continue
		}
		if actor.UserID != owner || owner <= 0 || actor.SessionHash == "" {
			return ErrAccountAccess
		}
		var count int64
		public, publicBound := tx.Statement.Context.Value(publicNativeIdentityAuthorityKey{}).(publicNativeIdentityAuthority)
		session := tx.Model(&Session{}).Where("hash=? AND user_id=? AND expires_unix>unixepoch()", actor.SessionHash, owner)
		if !publicBound {
			session = session.Where(`NOT EXISTS(SELECT 1 FROM native_accesses a JOIN native_families f ON f.id=a.family_id
WHERE a.hash=sessions.hash AND f.identity_lane=?)`, PublicNativeLane)
		}
		if err := session.Count(&count).Error; err != nil {
			return err
		}
		if count != 1 {
			return ErrAccountAccess
		}
		if publicBound {
			if err := tx.Raw(`SELECT count(*) FROM native_accesses a
JOIN native_families f ON f.id=a.family_id JOIN public_native_identity_policy p ON p.id=1
WHERE a.hash=? AND f.identity_lane=? AND f.identity_revision=? AND (`+publicNativePolicyMatch+`)`,
				actor.SessionHash, PublicNativeLane, public.revision, public.until, public.revision,
				public.until, public.revision, public.until).Scan(&count).Error; err != nil {
				return err
			}
			if count != 1 {
				return ErrAccountAccess
			}
			continue
		}
		if revision, checked := tx.Statement.Context.Value(nativeIdentityAuthorityKey{}).(int64); checked {
			if err := tx.Raw(`SELECT count(*) FROM native_accesses a
JOIN native_families f ON f.id=a.family_id JOIN native_identity_policy p ON p.id=1
WHERE a.hash=? AND f.identity_lane='app' AND f.identity_revision=? AND
((p.active=1 AND p.revision=f.identity_revision) OR
(p.active=0 AND p.sync_revision=f.identity_revision AND p.sync_until>unixepoch()))`, actor.SessionHash, revision).Scan(&count).Error; err != nil {
				return err
			}
			if count != 1 {
				return ErrAccountAccess
			}
		}
	}
	return nil
}

func nativePlanningAuthority(tx *gorm.DB, owner int64, options []PersonalPlanning) error {
	for _, option := range options {
		if err := nativeActorAuthority(tx, owner, option.Actor); err != nil {
			return err
		}
	}
	return nil
}

func nativeSchemaChecksum() string {
	sum := sha256.Sum256([]byte(nativeSchemaSQL()))
	return hex.EncodeToString(sum[:])
}

func nativeSchemaSQL() string {
	return migrations.Initial + migrations.Shopping + migrations.Favorites + migrations.Email + migrations.EmailIdentity + migrations.EmailLimits + migrations.SignUp + migrations.EmailVerification + migrations.EmailChange + migrations.PasswordRecovery + migrations.Feedback + migrations.AccountLifecycle + migrations.PersonalRecipes + migrations.PersonalPhotos + migrations.PersonalPlanning + migrations.RecipeImports + migrations.NativeSessions
}

func (s *Store) migrateNativeSessions(ctx context.Context) error {
	tx, err := s.SQL.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var version int
	var checksum string
	var dirty bool
	if err := tx.QueryRowContext(ctx, "SELECT version,checksum,dirty FROM schema_migrations").Scan(&version, &checksum, &dirty); err != nil {
		return err
	}
	if version != 16 || checksum != recipeImportSchemaChecksum() || dirty {
		return errors.New("unexpected schema before native session migration")
	}
	if _, err := tx.ExecContext(ctx, migrations.NativeSessions); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE schema_migrations SET version=17,checksum=?,dirty=0 WHERE version=16", nativeSchemaChecksum()); err != nil {
		return err
	}
	return tx.Commit()
}
