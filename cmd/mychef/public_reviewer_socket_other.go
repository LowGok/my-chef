//go:build !linux

package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/LowGok/my-chef/internal/config"
	httpapi "github.com/LowGok/my-chef/internal/http"
)

func startActivatedPublicReviewer(context.Context, *httpapi.API, config.PublicReviewerIngress, *slog.Logger) (func(), error) {
	return nil, errors.New("activated reviewer ingress requires Linux")
}

func runPublicReviewerRelay([]string) int {
	slog.Error("activated reviewer relay requires Linux")
	return 2
}
