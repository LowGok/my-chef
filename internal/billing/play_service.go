package billing

import (
	"context"
	"time"
)

const (
	playPullWake       = 15 * time.Second
	playQueueWake      = time.Minute
	playDrainBudget    = 9 * time.Minute
	playUnhealthyAfter = 3
)

type PlayStage string

const (
	PlayCatalogStage PlayStage = "play_sandbox_catalog"
	PlayPullStage    PlayStage = "play_notice_pull"
	PlayNoticeStage  PlayStage = "play_notice_queue"
	PlayKnownStage   PlayStage = "play_known_subscriptions"
)

// PlayWorkerHealth contains aggregate status only. Stage reports can be called
// from either lane, so the reporting function must be safe for concurrent use.
type PlayWorkerHealth struct {
	Stage       PlayStage
	Degraded    bool
	Outstanding int
}

type PlayService struct {
	pull    func(context.Context) (int, error)
	drain   func(context.Context) (ReconcileBatch, error)
	known   func(context.Context) (ReconcileBatch, error)
	report  func(PlayWorkerHealth)
	restore func(context.Context, string, string, func(func() error) error) (CheckoutResult, error)
}

// Restore commits eligible public recovery to this service's work queue.
func (s *PlayService) Restore(ctx context.Context, owner, token string, fence func(func() error) error) (CheckoutResult, error) {
	if s == nil || s.restore == nil || fence == nil {
		return CheckoutResult{}, ErrStoreUnavailable
	}
	return s.restore(ctx, owner, token, fence)
}

// NewPlayService keeps the worker disabled unless the deployment explicitly
// supplies both the Play connection and an authenticated Pub/Sub pull source.
func NewPlayService(pull *PlayPull, inbox *PlayInbox,
	withOwner func(context.Context, string, func() error) error, beginAckOwner func(context.Context, string) (func(), error),
	report func(PlayWorkerHealth)) (*PlayService, error) {
	if inbox != nil && inbox.public {
		return nil, ErrStoreUnavailable
	}
	return newPlayService(pull, inbox, withOwner, beginAckOwner, report)
}

// NewPublicPlayService uses the protected production runtime for the exact
// Pub/Sub subscription and Publisher package. Admission does not depend on
// new checkout, since an already-authorized purchase may arrive after a stop.
func NewPublicPlayService(ctx context.Context, pull *PlayPull, inbox *PlayInbox,
	withOwner func(context.Context, string, func() error) error, beginAckOwner func(context.Context, string) (func(), error),
	admit func(context.Context) (func(), error), report func(PlayWorkerHealth)) (*PlayService, error) {
	if inbox == nil || !inbox.public || inbox.env != Production || inbox.journal.generation == "" ||
		pull == nil || pull.cfg.Package != AppSandboxBundle || withOwner == nil || beginAckOwner == nil || admit == nil {
		return nil, ErrStoreUnavailable
	}
	if err := inbox.journal.CurrentRuntime(ctx); err != nil {
		return nil, err
	}
	if err := checkCompletionStorage(ctx, inbox.journal.db, "billing_play_public_ack_windows", playPublicAckSchema); err != nil {
		return nil, err
	}
	service, err := newPlayService(pull, inbox, withOwner, beginAckOwner, report)
	if err != nil {
		return nil, err
	}
	managed := *inbox
	managed.completionMode = playWorkerCompletion
	guard := func(ctx context.Context) context.Context {
		return WithProviderSubmission(ctx, func(ctx context.Context) (func(), error) {
			if err := inbox.journal.CurrentRuntime(ctx); err != nil {
				return nil, err
			}
			return admit(ctx)
		})
	}
	ownerProof := PlayReconciler{Inbox: inbox, beginAckOwner: beginAckOwner}
	service.restore = func(ctx context.Context, owner, token string, fence func(func() error) error) (CheckoutResult, error) {
		return managed.Restore(ownerProof.bindPublicProofOwner(guard(ctx), owner), owner, token, fence)
	}
	rawPull := service.pull
	service.pull = func(ctx context.Context) (int, error) {
		ctx = guard(ctx)
		if err := admitProviderProof(ctx); err != nil {
			return 0, err
		}
		return rawPull(ctx)
	}
	guardedBatch := func(run func(context.Context) (ReconcileBatch, error)) func(context.Context) (ReconcileBatch, error) {
		return func(ctx context.Context) (ReconcileBatch, error) {
			ctx = guard(ctx)
			if err := admitProviderProof(ctx); err != nil {
				return ReconcileBatch{}, err
			}
			return run(ctx)
		}
	}
	service.drain, service.known = guardedBatch(service.drain), guardedBatch(service.known)
	return service, nil
}

func newPlayService(pull *PlayPull, inbox *PlayInbox,
	withOwner func(context.Context, string, func() error) error, beginAckOwner func(context.Context, string) (func(), error),
	report func(PlayWorkerHealth)) (*PlayService, error) {
	if inbox == nil && pull == nil {
		return nil, nil
	}
	if inbox == nil || pull == nil || withOwner == nil {
		return nil, ErrStoreUnavailable
	}
	provider, ok := inbox.provider.(*PlayProvider)
	if !ok || provider == nil || inbox.env != provider.cfg.Environment || pull.cfg.Package != provider.cfg.Package {
		return nil, ErrStoreUnavailable
	}
	if inbox.appSandbox {
		if beginAckOwner == nil {
			return nil, ErrStoreUnavailable
		}
		if err := CheckAppSandboxCompletionStorage(context.Background(), inbox.journal.db, Play); err != nil {
			return nil, err
		}
	}
	now := time.Now
	if inbox.public {
		now = provider.now
	}
	runner := PlayReconciler{Inbox: inbox, Acknowledge: provider.Acknowledge, AcknowledgeReplacement: provider.AcknowledgeReplacement,
		WithLiveOwner: withOwner, beginAckOwner: beginAckOwner, Now: now}
	return &PlayService{
		pull: func(ctx context.Context) (int, error) {
			return pull.Poll(ctx, func(ctx context.Context, notice PlayNotice) error {
				if inbox.public {
					ctx = runner.bindPublicDiscovery(ctx, notice.Token)
				}
				return inbox.Retain(ctx, notice, now())
			})
		},
		drain: runner.RunBatch, known: runner.PollKnown, report: report,
	}, nil
}

func (s *PlayService) Run(ctx context.Context) {
	if s == nil {
		return
	}
	pull, retry, known := time.NewTicker(playPullWake), time.NewTicker(playQueueWake), time.NewTicker(playQueueWake)
	defer pull.Stop()
	defer retry.Stop()
	defer known.Stop()
	s.run(ctx, pull.C, retry.C, known.C)
}

func (s *PlayService) run(ctx context.Context, pull, retry, known <-chan time.Time) {
	wake := make(chan struct{}, 1)
	pullDone := make(chan struct{})
	go func() {
		defer close(pullDone)
		var health playStageHealth
		for ctx.Err() == nil {
			n, err := s.pull(ctx)
			if n > 0 && ctx.Err() == nil {
				select {
				case wake <- struct{}{}:
				default:
				}
			}
			if ctx.Err() == nil {
				s.record(&health, PlayPullStage, 0, err)
			}
			select {
			case <-ctx.Done():
				return
			case <-pull:
			}
		}
	}()
	defer func() { <-pullDone }()
	knownDone := make(chan struct{})
	go func() {
		defer close(knownDone)
		var health playStageHealth
		for ctx.Err() == nil {
			s.work(ctx, PlayKnownStage, s.known, &health)
			select {
			case <-ctx.Done():
				return
			case <-known:
			}
		}
	}()
	defer func() { <-knownDone }()
	var health playStageHealth
	for ctx.Err() == nil {
		s.work(ctx, PlayNoticeStage, s.drain, &health)
		select {
		case <-ctx.Done():
			return
		case <-retry:
		case <-wake:
		}
	}
}

func (s *PlayService) work(ctx context.Context, stage PlayStage, run func(context.Context) (ReconcileBatch, error), health *playStageHealth) {
	work, cancel := context.WithTimeout(ctx, playDrainBudget)
	batch, err := run(work)
	if err == nil {
		err = work.Err()
	}
	cancel()
	if ctx.Err() == nil {
		s.record(health, stage, batch.Failed, err)
	}
}

type playStageHealth struct {
	consecutive int
	degraded    bool
}

func (s *PlayService) record(health *playStageHealth, stage PlayStage, failed int, err error) {
	if err != nil {
		health.consecutive = min(health.consecutive+1, playUnhealthyAfter)
	} else {
		health.consecutive = 0
	}
	degraded := failed > 0 || health.consecutive >= playUnhealthyAfter || err != nil && health.degraded
	if degraded != health.degraded && s.report != nil {
		s.report(PlayWorkerHealth{Stage: stage, Degraded: degraded, Outstanding: failed})
	}
	health.degraded = degraded
}
