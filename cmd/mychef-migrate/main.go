package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/config"
	"github.com/LowGok/my-chef/internal/email/mailqueue"
	"github.com/LowGok/my-chef/internal/importer"
	"github.com/LowGok/my-chef/internal/newsletter"
	"github.com/LowGok/my-chef/internal/store"
	"gorm.io/gorm"
)

func main() {
	syscall.Umask(0o077)
	if err := run(); err != nil {
		var detail *importer.Error
		if errors.As(err, &detail) {
			_ = json.NewEncoder(os.Stderr).Encode(detail)
		}
		fmt.Fprintln(os.Stderr, "Migration failed; database was not approved for service. Check the local database and migration state.")
		os.Exit(1)
	}
}
func run() error {
	if len(os.Args) < 2 {
		return fmt.Errorf("usage: mychef-migrate up|import|backup|restore|premium-journal-up --db PATH")
	}
	flags := flag.NewFlagSet(os.Args[1], flag.ContinueOnError)
	path := flags.String("db", "", "SQLite path")
	sourceEnv := flags.String("source-env", "MYCHEF_POSTGRES_URL", "environment variable containing the PostgreSQL URL")
	schema := flags.String("schema", "public", "source schema")
	file := flags.String("file", "", "backup destination or restore source")
	lifecycle := flags.String("lifecycle-db", os.Getenv("MYCHEF_LIFECYCLE_DB"), "independent lifecycle journal path")
	var appSandboxStore billing.Store
	flags.Func("app-sandbox-billing-store", "restore only: require the Pilot completion journal for apple or play", func(value string) error {
		if os.Args[1] != "restore" {
			return errors.New("requires restore")
		}
		if appSandboxStore != "" {
			return errors.New("may be specified only once")
		}
		switch billing.Store(value) {
		case billing.Apple, billing.Play:
			appSandboxStore = billing.Store(value)
			return nil
		default:
			return errors.New("expected apple or play")
		}
	})
	if err := flags.Parse(os.Args[2:]); err != nil {
		return err
	}
	if os.Args[1] == "restore" && flags.NArg() != 0 {
		return errors.New("restore does not accept positional arguments")
	}
	if *path == "" {
		return fmt.Errorf("--db is required")
	}
	if *lifecycle == "" {
		*lifecycle = *path + ".lifecycle"
	}
	if os.Args[1] == "premium-journal-up" {
		if flags.NArg() != 0 {
			return errors.New("premium-journal-up does not accept positional arguments")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := store.MigratePremiumJournal(ctx, *path, *lifecycle); err != nil {
			return err
		}
		fmt.Println("Verified Premium journal schema is ready.")
		return nil
	}
	if os.Args[1] == "backup" || os.Args[1] == "restore" {
		if *file == "" {
			return fmt.Errorf("--file is required")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if os.Args[1] == "restore" {
			settings, err := config.LoadEmailProofKeys()
			if err != nil {
				return err
			}
			options := store.AccountRestoreOptions{
				JournalPath:            *lifecycle,
				TraceRoot:              os.Getenv("MYCHEF_TRACE_DIR"),
				AppSandboxBillingStore: appSandboxStore,
				Cleanup: func(ctx context.Context, tx *gorm.DB, u store.User) error {
					manager := &auth.Manager{RecoveryRateKey: settings.RateKey}
					return manager.EraseAccountLinks(ctx, tx, u, time.Now().UTC())
				},
			}
			if len(settings.RateKey) == 32 {
				key, err := store.DeriveNewsletterIdentityKey(settings.RateKey)
				if err != nil {
					return err
				}
				options.NewsletterIdentityKey = key
			}
			if err := store.Restore(ctx, *file, *path, options); err != nil {
				return err
			}
		} else {
			s, err := store.OpenReadOnly(*path)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			journal, err := s.OpenLifecycleJournalReadOnly(ctx, *lifecycle)
			if err != nil {
				return err
			}
			_ = journal.Close()
			if err = s.Backup(ctx, *file); err != nil {
				return err
			}
		}
		fmt.Println("Verified database snapshot published; existing files were not replaced.")
		return nil
	}
	if os.Args[1] == "import" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		source := os.Getenv(*sourceEnv)
		if source == "" {
			return fmt.Errorf("source environment variable is required")
		}
		report, err := importer.Import(ctx, source, *path, *schema)
		if err != nil {
			return err
		}
		s, err := store.Open(*path, false)
		if err != nil {
			return err
		}
		defer func() { _ = s.Close() }()
		if err = prepareLifecycle(ctx, s, *lifecycle); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(report)
	}
	if os.Args[1] != "up" {
		return fmt.Errorf("unsupported command")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := upgradeApplication(ctx, *path, *lifecycle); err != nil {
		return err
	}
	fmt.Println("Database schema and lifecycle journal are initialized.")
	return nil
}

// The rollback boundary is the first primary write. Hold both locks and
// authenticate any existing pair before opening it read-write.
func upgradeApplication(ctx context.Context, path, journalPath string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	journalPath, err = filepath.Abs(journalPath)
	if err != nil {
		return err
	}
	if path == journalPath {
		return store.ErrLifecycleJournal
	}
	unlock, err := store.LockApplication(path)
	if err != nil {
		return err
	}
	defer unlock()
	unlockJournal, err := store.LockApplication(journalPath)
	if err != nil {
		return err
	}
	defer unlockJournal()

	if err := checkUpgradePair(ctx, path, journalPath); err != nil {
		return err
	}
	s, err := store.Open(path, true)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	if err := s.Migrate(ctx); err != nil {
		return err
	}
	return prepareLifecycleLocked(ctx, s, journalPath)
}

func checkUpgradePair(ctx context.Context, path, journalPath string) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if _, journalErr := os.Lstat(journalPath); errors.Is(journalErr, os.ErrNotExist) {
			return nil
		}
		return store.ErrLifecycleJournal
	} else if err != nil {
		return err
	}
	probe, err := store.OpenReadOnly(path)
	if err != nil {
		return err
	}
	defer func() { _ = probe.Close() }()
	return probe.CheckLifecycleMigrationPair(ctx, journalPath)
}

func prepareLifecycle(ctx context.Context, s *store.Store, path string) error {
	unlockJournal, err := store.LockApplication(path)
	if err != nil {
		return err
	}
	defer unlockJournal()
	return prepareLifecycleLocked(ctx, s, path)
}

func prepareLifecycleLocked(ctx context.Context, s *store.Store, path string) error {
	journal, err := s.InitializeLifecycleJournal(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = journal.Close() }()
	settings, err := config.LoadEmailProofKeys()
	if err != nil {
		return err
	}
	var identityKey *store.NewsletterIdentityKey
	if len(settings.RateKey) == 32 {
		identityKey, err = store.DeriveNewsletterIdentityKey(settings.RateKey)
		if err != nil {
			return err
		}
	}
	bound, err := s.ConfigureNewsletterIdentityIfBound(ctx, identityKey)
	if err != nil {
		return err
	}
	none := os.Getenv("MYCHEF_NEWSLETTER_PENDING_DAYS") == "none" && os.Getenv("MYCHEF_NEWSLETTER_WITHDRAWN_DAYS") == "none"
	mode := os.Getenv("MYCHEF_NEWSLETTER_MODE")
	wanted := none && (mode == "enabled" || mode == "fixture" || bound)
	if bound && !none {
		return errors.New("newsletter namespace retention configuration unavailable")
	}
	if wanted {
		if identityKey == nil {
			return errors.New("newsletter namespace key unavailable")
		}
		if err := journal.InitializeNewsletterIdentity(ctx, identityKey); err != nil {
			return err
		}
	}
	manager := &auth.Manager{RecoveryRateKey: settings.RateKey}
	opts := store.AccountDeletionOptions{Cleanup: func(tx *gorm.DB, u store.User) error { return manager.EraseAccountLinks(ctx, tx, u, time.Now().UTC()) }, Capture: func(tx *gorm.DB, u store.User, inc string) error {
		return journal.CaptureAccountTraces(ctx, tx, u.ID, inc, os.Getenv("MYCHEF_TRACE_DIR"))
	}}
	if err := journal.ReconcileAccountDeletions(ctx, opts); err != nil {
		return err
	}
	if !wanted {
		return nil
	}
	if err := journal.ReconcileNewsletterIdentityIntents(ctx); err != nil {
		return err
	}
	if err := journal.BackfillNewsletterIdentities(ctx, identityKey); err != nil {
		return err
	}
	keys, err := mailqueue.NewProofKeys(settings.Active, settings.Keys)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	origin := os.Getenv("MYCHEF_NEWSLETTER_ORIGIN")
	if origin == "" {
		origin = cfg.Origin
	}
	service := &newsletter.Service{Store: s, Keys: keys, RateKey: settings.RateKey, Origin: origin, ConsentVersion: os.Getenv("MYCHEF_NEWSLETTER_CONSENT_VERSION"), Lifecycle: journal}
	return service.Maintain(ctx, journal, config.NewsletterRetention{NoExpiry: true}, config.NewsletterRetention{NoExpiry: true}, opts)
}
