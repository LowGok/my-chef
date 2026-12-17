package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"

	"github.com/LowGok/my-chef/internal/billing"
)

type deletionOrigin struct {
	device, inode, pathScope string
	baseline                 []byte
	checkpoint               os.FileInfo
}

func (s *Store) originalFile(current os.FileInfo) (string, string, error) {
	if current == nil || s.identity == nil || !current.Mode().IsRegular() || !os.SameFile(current, s.identity) {
		return "", "", ErrLifecycleUncertain
	}
	info, ok := current.Sys().(*syscall.Stat_t)
	if !ok {
		return "", "", ErrLifecycleUncertain
	}
	return strconv.FormatUint(uint64(info.Dev), 16), strconv.FormatUint(uint64(info.Ino), 16), nil
}

func (j *LifecycleJournal) unresolvedDeletion(ctx context.Context) error {
	var pending bool
	if err := j.store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM lifecycle_deletions WHERE state='prepared')`).Scan(&pending); err != nil {
		return ErrLifecycleJournal
	}
	if pending {
		return ErrLifecycleUncertain
	}
	return nil
}

// CheckServing refuses new app work while a deletion outcome is unresolved.
// It does not accept the absence of an app receipt as a rollback proof.
func (j *LifecycleJournal) CheckServing(ctx context.Context) error {
	if err := j.CheckAvailable(ctx); err != nil {
		return err
	}
	return j.unresolvedDeletion(ctx)
}

// Stabilize the primary file while holding only the short account read fence.
// This query returns its connection before the full-file audit hash is read.
func (j *LifecycleJournal) checkpointDeletionOrigin(ctx context.Context) (deletionOrigin, error) {
	provisioned, err := hasBillingStorage(ctx, j.store.SQL)
	if err != nil || !provisioned {
		return deletionOrigin{}, err
	}
	if err := billing.CheckRuntimeStorage(ctx, j.store.SQL); err != nil {
		return deletionOrigin{}, ErrLifecycleJournal
	}
	current, err := os.Stat(j.app.Path)
	if err != nil {
		return deletionOrigin{}, ErrLifecycleUncertain
	}
	dev, ino, err := j.app.originalFile(current)
	if err != nil {
		return deletionOrigin{}, err
	}
	var busy, log, done int
	if err := j.app.SQL.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &done); err != nil || busy != 0 || log != 0 || done != 0 {
		return deletionOrigin{}, ErrLifecycleUncertain
	}
	checkpoint, err := os.Stat(j.app.Path)
	if err != nil || !os.SameFile(current, checkpoint) {
		return deletionOrigin{}, ErrLifecycleUncertain
	}
	return deletionOrigin{device: dev, inode: ino, checkpoint: checkpoint}, nil
}

// Read the checkpointed file without the account-work fence or a SQLite
// connection. This digest is for audit. It cannot resolve a prepared intent.
func (j *LifecycleJournal) hashDeletionOrigin(ctx context.Context, op, inc string, origin deletionOrigin, opts AccountDeletionOptions) (deletionOrigin, error) {
	if origin.checkpoint == nil {
		return origin, nil
	}
	file, err := os.Open(j.app.Path)
	if err != nil {
		return deletionOrigin{}, ErrLifecycleUncertain
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !origin.matchesCheckpoint(opened) {
		return deletionOrigin{}, ErrLifecycleUncertain
	}
	key, err := j.deletionOriginKey(ctx)
	if err != nil {
		return deletionOrigin{}, err
	}
	defer clear(key)
	origin.pathScope = deletionPathScope(key, j.app.Path)
	digest := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(digest, "mychef/deletion/baseline/v1\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00", j.binding, origin.device, origin.inode, origin.pathScope, op, inc)
	if err := deletionFault(opts, "baseline"); err != nil {
		return deletionOrigin{}, ErrLifecycleUncertain
	}
	if _, err := io.Copy(digest, deletionBaselineReader{ctx: ctx, file: file}); err != nil || ctx.Err() != nil {
		return deletionOrigin{}, ErrLifecycleUncertain
	}
	origin.baseline = digest.Sum(nil)
	if err := j.verifyDeletionBaseline(origin); err != nil {
		return deletionOrigin{}, err
	}
	return origin, nil
}

func (origin deletionOrigin) matchesCheckpoint(file os.FileInfo) bool {
	return os.SameFile(origin.checkpoint, file) && file.Size() == origin.checkpoint.Size() &&
		file.ModTime().Equal(origin.checkpoint.ModTime())
}

func (j *LifecycleJournal) verifyDeletionBaseline(origin deletionOrigin) error {
	if origin.checkpoint == nil {
		return nil
	}
	current, err := os.Stat(j.app.Path)
	if err != nil || !origin.matchesCheckpoint(current) {
		return ErrLifecycleUncertain
	}
	return nil
}

type deletionBaselineReader struct {
	ctx  context.Context
	file *os.File
}

func (r deletionBaselineReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.file.Read(buffer)
}

func (j *LifecycleJournal) deletionOriginKey(ctx context.Context) ([]byte, error) {
	var key []byte
	if err := j.store.SQL.QueryRowContext(ctx, `SELECT key FROM billing_privacy_key WHERE singleton=1`).Scan(&key); err != nil || len(key) != 32 {
		return nil, ErrLifecycleJournal
	}
	return key, nil
}

func deletionPathScope(key []byte, path string) string {
	digest := hmac.New(sha256.New, key)
	_, _ = io.WriteString(digest, "mychef/deletion/volume-path/v1\x00"+path)
	return hex.EncodeToString(digest.Sum(nil))
}

func (j *LifecycleJournal) deletionOriginMatches(ctx context.Context, op string) error {
	current, err := os.Stat(j.app.Path)
	if err != nil {
		return ErrLifecycleUncertain
	}
	dev, ino, err := j.app.originalFile(current)
	if err != nil {
		return err
	}
	key, err := j.deletionOriginKey(ctx)
	if err != nil {
		return err
	}
	var exists bool
	if err := j.store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_deletion_origins d
 JOIN billing_app_origins a USING(generation) WHERE d.operation=? AND a.device=? AND a.inode=? AND a.lifecycle_binding=? AND a.path_scope=?)`,
		op, dev, ino, j.binding, deletionPathScope(key, j.app.Path)).Scan(&exists); err != nil {
		return ErrLifecycleJournal
	}
	if !exists {
		return ErrLifecycleUncertain
	}
	return nil
}
