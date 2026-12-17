package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/notifications"
	"github.com/LowGok/my-chef/internal/store"
)

type pushConfig struct {
	StorageKey   string
	Apple        *notifications.ApplePush
	Google       *notifications.GooglePush
	App          *pushIdentityConfig
	Public       *pushIdentityConfig
	AppleHandoff *appleHandoffConfig
}

type appleHandoffConfig struct {
	Builds []appleHandoffBuildConfig
}

type appleHandoffBuildConfig struct {
	Lane           string
	Category       uint32
	BundleVersion  string
	ArtifactSHA256 string
}

type pushIdentityConfig struct {
	Apple  *notifications.ApplePush
	Google *notifications.GooglePush
}

func selectPushSender(lane string, preview, app, public *notifications.PushSender) *notifications.PushSender {
	switch lane {
	case "", "preview":
		return preview
	case "app":
		return app
	case store.PublicNativeLane:
		return public
	default:
		return nil
	}
}

func configurePush(s *store.Store, read store.PersonalEntitlementReader, fixture bool) (*store.ReminderSettings, notifications.Send, store.AppleReminderVerifier, error) {
	path := os.Getenv("MYCHEF_PUSH_CONFIG_FILE")
	if path == "" {
		if fixture && os.Getenv("MYCHEF_PUSH_FIXTURE") == "1" {
			key := make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				return nil, nil, nil, err
			}
			defer clear(key)
			settings, err := store.NewReminderSettings(s, key, read, nil)
			return settings, func(context.Context, notifications.Delivery) notifications.Result {
				return notifications.Result{State: notifications.Accepted}
			}, nil, err
		}
		return nil, nil, nil, nil
	}
	if fixture {
		return nil, nil, nil, errors.New("live push is disabled in fixture mode")
	}
	invalid := errors.New("invalid private push configuration")
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, invalid
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 64<<10 {
		return nil, nil, nil, invalid
	}
	var cfg pushConfig
	d := json.NewDecoder(io.LimitReader(f, 64<<10))
	d.DisallowUnknownFields()
	if d.Decode(&cfg) != nil || d.Decode(new(any)) != io.EOF {
		return nil, nil, nil, invalid
	}
	key, err := base64.StdEncoding.Strict().DecodeString(cfg.StorageKey)
	if err != nil {
		return nil, nil, nil, invalid
	}
	defer clear(key)
	var previewSender *notifications.PushSender
	if cfg.Apple != nil || cfg.Google != nil {
		previewSender, err = notifications.NewIdentityPushSender("preview", cfg.Apple, cfg.Google)
		if err != nil {
			return nil, nil, nil, invalid
		}
	}
	var appSender *notifications.PushSender
	if cfg.App != nil {
		appSender, err = notifications.NewIdentityPushSender("app", cfg.App.Apple, cfg.App.Google)
		if err != nil {
			return nil, nil, nil, invalid
		}
	}
	var publicSender *notifications.PushSender
	if cfg.Public != nil {
		publicSender, err = notifications.NewIdentityPushSender(store.PublicNativeLane, cfg.Public.Apple, cfg.Public.Google)
		if err != nil {
			return nil, nil, nil, invalid
		}
	}
	if previewSender == nil && appSender == nil && publicSender == nil {
		return nil, nil, nil, invalid
	}
	settings, err := store.NewReminderSettings(s, key, read, nil)
	if err != nil {
		return nil, nil, nil, invalid
	}
	if previewSender == nil {
		settings.SetProviderAvailability(func(string) bool { return false })
	} else {
		if err := settings.SetIdentityProviderRoute("preview", previewSender.Environment(), previewSender.Supports); err != nil {
			return nil, nil, nil, invalid
		}
	}
	if appSender != nil {
		if err := settings.SetIdentityProviderRoute("app", appSender.Environment(), appSender.Supports); err != nil {
			return nil, nil, nil, invalid
		}
	}
	if publicSender != nil {
		if err := settings.SetIdentityProviderRoute(store.PublicNativeLane, publicSender.Environment(), publicSender.Supports); err != nil {
			return nil, nil, nil, invalid
		}
	}
	verify, err := cfg.appleReminderVerifier(settings)
	if err != nil {
		return nil, nil, nil, invalid
	}
	return settings, func(ctx context.Context, d notifications.Delivery) notifications.Result {
		selected := selectPushSender(d.IdentityLane, previewSender, appSender, publicSender)
		if selected == nil {
			return notifications.Result{State: notifications.Permanent}
		}
		return selected.Send(ctx, d)
	}, verify, nil
}

func (cfg pushConfig) appleReminderVerifier(settings *store.ReminderSettings) (store.AppleReminderVerifier, error) {
	if cfg.AppleHandoff == nil {
		return nil, nil
	}
	// The enabled transition is between one reviewed Pilot and one reviewed
	// public artifact. Other reminder deliveries use their normal route.
	if len(cfg.AppleHandoff.Builds) != 2 || cfg.App == nil || cfg.Public == nil ||
		cfg.App.Apple == nil || cfg.Public.Apple == nil {
		return nil, auth.ErrAppAttest
	}
	pilot := cfg.App.Apple
	public := cfg.Public.Apple
	// Both routes have already passed the sender's bundle/topic and key checks.
	if pilot.Environment != "production" || public.Environment != "production" || pilot.Team != public.Team {
		return nil, auth.ErrAppAttest
	}

	builds := make([]auth.AppleReminderBuild, 0, len(cfg.AppleHandoff.Builds))
	var pilotBuild, publicBuild bool
	for _, row := range cfg.AppleHandoff.Builds {
		if len(row.ArtifactSHA256) != 64 {
			return nil, auth.ErrAppAttest
		}
		raw, err := hex.DecodeString(row.ArtifactSHA256)
		if err != nil || hex.EncodeToString(raw) != row.ArtifactSHA256 {
			return nil, auth.ErrAppAttest
		}
		builds = append(builds, auth.AppleReminderBuild{
			Lane: row.Lane, Category: row.Category, BundleVersion: row.BundleVersion, Artifact: [32]byte(raw),
		})
		pilotBuild = pilotBuild || row.Lane == "app"
		publicBuild = publicBuild || row.Lane == store.PublicNativeLane
	}
	if !pilotBuild || !publicBuild {
		return nil, auth.ErrAppAttest
	}
	return auth.NewAppleReminderVerifier(settings, public.Team+"."+public.Topic, builds)
}

func runPushWorker(ctx context.Context, settings *store.ReminderSettings, send notifications.Send, logger *slog.Logger) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	nextHealth := time.Now()
	for {
		for range 16 {
			if ctx.Err() != nil {
				return
			}
			sent, err := settings.RunReminderStep(ctx, send)
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("planning reminder worker step failed")
				}
				break
			}
			if !sent {
				break
			}
		}
		if now := time.Now(); !now.Before(nextHealth) && ctx.Err() == nil {
			nextHealth = now.Add(5 * time.Minute)
			health, err := settings.ReminderHealth(ctx)
			if err != nil {
				logger.Warn("planning reminder queue health unavailable")
			} else {
				logger.Info("planning reminder queue", "queued", health.Queued, "retrying", health.Retrying,
					"provider_accepted", health.Accepted, "uncertain", health.Uncertain,
					"terminal_failure", health.Rejected, "expired", health.Expired,
					"unavailable_zone_evaluations", health.ZoneFailures, "oldest_due_seconds", health.OldestDueSeconds)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
