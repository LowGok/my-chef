package providers

import (
	"context"
	"net/http"
)

type PlannerDispatchStage string

const (
	PlannerTextDispatch   PlannerDispatchStage = "gemini-text"
	PlannerImageDispatch  PlannerDispatchStage = "gemini-image"
	PlannerUploadDispatch PlannerDispatchStage = "cloudinary-upload"
)

type plannerDispatchContextKey struct{}
type plannerSubmissionContextKey struct{}
type plannerSubmission func(context.Context, context.CancelFunc, PlannerDispatchStage) (func(), error)

// WithPlannerDispatch connects an external request to its admitted operation.
func WithPlannerDispatch(ctx context.Context, admit func(PlannerDispatchStage) error) context.Context {
	return context.WithValue(ctx, plannerDispatchContextKey{}, admit)
}

// WithPlannerSubmission holds ordinary public authority through the provider
// write. The worker's context bounds writes that never reach the provider.
func WithPlannerSubmission(ctx context.Context, begin func(context.Context, context.CancelFunc, PlannerDispatchStage) (func(), error)) context.Context {
	return context.WithValue(ctx, plannerSubmissionContextKey{}, plannerSubmission(begin))
}

type plannerTransport struct {
	base  http.RoundTripper
	admit func(PlannerDispatchStage) error
	begin plannerSubmission
	stage PlannerDispatchStage
}

func (t plannerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.begin != nil {
		return t.submit(req)
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	if err := t.admit(t.stage); err != nil {
		return nil, err
	}
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(req)
}

func (p *Remote) plannerDo(stage PlannerDispatchStage, req *http.Request) (*http.Response, error) {
	admit, _ := req.Context().Value(plannerDispatchContextKey{}).(func(PlannerDispatchStage) error)
	begin, _ := req.Context().Value(plannerSubmissionContextKey{}).(plannerSubmission)
	if admit == nil && begin == nil {
		if p.options.RequirePlannerDispatch {
			return nil, Failure("provider_unavailable")
		}
		return p.options.Client.Do(req)
	}
	client := *p.options.Client
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = plannerTransport{base: transport, admit: admit, begin: begin, stage: stage}
	return client.Do(req)
}
