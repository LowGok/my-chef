package main

import (
	"context"

	"github.com/LowGok/my-chef/internal/config"
	"github.com/LowGok/my-chef/internal/newsletter"
	"github.com/LowGok/my-chef/internal/store"
)

func newsletterReady(settings config.Newsletter, storage, email, keys, failed bool) bool {
	return allNewsletterChecks(newsletterChecks(settings, storage, email, keys, failed))
}

func allNewsletterChecks(checks map[string]bool) bool {
	for _, ready := range checks {
		if !ready {
			return false
		}
	}
	return true
}

func newsletterChecks(settings config.Newsletter, storage, email, keys, failed bool) map[string]bool {
	// A backend without the full application's paired-store checks cannot
	// grant identity compatibility in enabled mode.
	checks := settings.Readiness(storage, email, keys, false)
	checks["worker"] = !failed
	return checks
}

type appNewsletterHealth struct {
	settings          config.Newsletter
	service           *newsletter.Service
	storage, delivery func(context.Context) bool
	workerFailed      func() bool
}

func newAppNewsletterHealth(settings config.Newsletter, n *newsletter.Service, storage, delivery func(context.Context) bool, failed func() bool) appNewsletterHealth {
	return appNewsletterHealth{settings: settings, service: n, storage: storage, delivery: delivery, workerFailed: failed}
}

func (h appNewsletterHealth) ready(ctx context.Context) bool {
	return allNewsletterChecks(h.checks(ctx))
}

func (h appNewsletterHealth) checks(ctx context.Context) map[string]bool {
	n := h.service
	keys := n != nil && n.Keys != nil && len(n.RateKey) == 32
	checks := newsletterChecks(h.settings, h.storage(ctx), h.delivery(ctx), keys, h.workerFailed())
	if h.settings.Mode == "enabled" {
		checks["identityCompatibility"] = keys && checks["storage"] && appNewsletterPairReady(ctx, n)
	}
	return checks
}

// Startup reconciles the complete registry before any worker starts. On each
// capture, check the current journal and the primary's binding without a scan
// of every subscriber or a write to either database.
func appNewsletterPairReady(ctx context.Context, n *newsletter.Service) bool {
	if n.Lifecycle == nil || n.Store == nil || n.Lifecycle.NewsletterFilesReady(ctx) != nil {
		return false
	}
	key, err := store.DeriveNewsletterIdentityKey(n.RateKey)
	if err != nil {
		return false
	}
	var current bool
	err = n.Store.SQL.QueryRowContext(ctx, `SELECT journal_bound=1 AND key_id=? AND key_version=?
 FROM newsletter_identity_namespace WHERE singleton=1`, key.ID(), key.Version()).Scan(&current)
	return err == nil && current
}
