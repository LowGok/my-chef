package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/LowGok/my-chef/internal/config"
	httpapi "github.com/LowGok/my-chef/internal/http"
)

func startPublicReviewerIngress(ctx context.Context, api *httpapi.API, cfg config.PublicReviewerIngress, logger *slog.Logger) (func(), error) {
	if cfg.Unix != nil {
		return startActivatedPublicReviewer(ctx, api, cfg, logger)
	}
	if cfg.Addr == "" {
		return func() {}, nil
	}
	handler, control, err := api.PublicReviewerEntry(ctx, cfg.AccessTeam, cfg.AccessAudience, cfg.AccessServiceID, cfg.AccountID, cfg.AccountInstance)
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, err
	}
	closeControl, err := startPrivateControl(cfg.ControlSocket, "public-reviewer.sock", true, publicReviewerOperator(control), logger)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("public reviewer listener stopped")
		}
	}()
	return func() {
		closeControl()
		_ = server.Close()
	}, nil
}

func writeReviewerOperatorStatus(w http.ResponseWriter, status any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}

func publicReviewerPermitMux(control *httpapi.PublicReviewerControl) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /policy", func(w http.ResponseWriter, _ *http.Request) {
		writeReviewerOperatorStatus(w, control.Status())
	})
	mux.HandleFunc("PUT /policy", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Instance         string `json:"instance"`
			ExpectedRevision *int64 `json:"expectedRevision"`
			ClosesAtUnix     *int64 `json:"closesAtUnix"`
		}
		reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512))
		reader.DisallowUnknownFields()
		if reader.Decode(&input) != nil || reader.Decode(new(any)) != io.EOF || input.Instance == "" ||
			input.ExpectedRevision == nil || input.ClosesAtUnix == nil || r.URL.RawQuery != "" || r.URL.ForceQuery {
			http.Error(w, "Invalid reviewer policy request", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		status, err := control.Change(ctx, httpapi.PublicReviewerPermit{
			Instance: input.Instance, ExpectedRevision: *input.ExpectedRevision, ClosesAtUnix: *input.ClosesAtUnix,
		})
		if err != nil {
			http.Error(w, "Reviewer permit unconfirmed. Read the current revision.", http.StatusConflict)
			return
		}
		writeReviewerOperatorStatus(w, status)
	})
	return mux
}

func publicReviewerOperator(control *httpapi.PublicReviewerControl) http.Handler {
	mux := publicReviewerPermitMux(control)
	mux.HandleFunc("GET /ordinary-policy", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			http.NotFound(w, r)
			return
		}
		status, err := control.OrdinaryStatus(r.Context())
		if err != nil {
			http.Error(w, "Ordinary policy unavailable.", http.StatusServiceUnavailable)
			return
		}
		writeReviewerOperatorStatus(w, status)
	})
	mux.HandleFunc("PUT /ordinary-policy", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Instance         string `json:"instance"`
			ExpectedRevision *int64 `json:"expectedRevision"`
			Active           *bool  `json:"active"`
		}
		reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512))
		reader.DisallowUnknownFields()
		if reader.Decode(&input) != nil || reader.Decode(new(any)) != io.EOF || input.Instance == "" ||
			input.ExpectedRevision == nil || input.Active == nil || r.URL.RawQuery != "" || r.URL.ForceQuery {
			http.Error(w, "Invalid ordinary policy request.", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		status, err := control.ChangeOrdinary(ctx, httpapi.PublicOrdinaryPermit{
			Instance: input.Instance, ExpectedRevision: *input.ExpectedRevision, Active: *input.Active,
		})
		if err != nil {
			http.Error(w, "Ordinary permit unconfirmed. Read the current revision.", http.StatusConflict)
			return
		}
		writeReviewerOperatorStatus(w, status)
	})
	return mux
}

func publicReviewerLocalOperator(control *httpapi.PublicReviewerControl) http.Handler {
	permit := publicReviewerPermitMux(control)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.RequestURI != "/policy" || r.URL.IsAbs() ||
			(r.Method != http.MethodGet && r.Method != http.MethodPut) {
			http.NotFound(w, r)
			return
		}
		permit.ServeHTTP(w, r)
	})
}
