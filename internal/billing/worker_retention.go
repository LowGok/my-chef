package billing

import "context"

type workerRetentionKey struct{}

type workerRetention struct {
	owner string
	fence func(context.Context, string, func() error) error
}

// WithWorkerRetention binds background journal intake to the approved account
// and worker window. Store responses are verified before the fence is taken.
func WithWorkerRetention(ctx context.Context, owner string, fence func(context.Context, string, func() error) error) context.Context {
	return context.WithValue(ctx, workerRetentionKey{}, workerRetention{owner: owner, fence: fence})
}

func retentionFrom(ctx context.Context) workerRetention {
	scope, _ := ctx.Value(workerRetentionKey{}).(workerRetention)
	return scope
}

func (scope workerRetention) commit(ctx context.Context, write func() error) error {
	if scope.fence == nil {
		return write()
	}
	if !validOwner(scope.owner) {
		return ErrPurchaseBinding
	}
	return scope.fence(ctx, scope.owner, write)
}

// claimWorkerState keeps lease updates under the same authorization as
// notice intake, without holding the fence during provider reconciliation.
func claimWorkerState[T any](ctx context.Context, scope workerRetention, claim func() (T, error)) (T, error) {
	var work T
	err := scope.commit(ctx, func() error {
		var err error
		work, err = claim()
		return err
	})
	return work, err
}
