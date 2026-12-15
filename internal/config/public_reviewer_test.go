package config

import "testing"

func TestPublicReviewerIngressIsOptInAndLoopbackOnly(t *testing.T) {
	for _, key := range []string{"MYCHEF_PUBLIC_REVIEWER_ADDR", "MYCHEF_PUBLIC_REVIEWER_ACCESS_TEAM", "MYCHEF_PUBLIC_REVIEWER_ACCESS_AUD", "MYCHEF_PUBLIC_REVIEWER_ACCESS_CLIENT_ID"} {
		t.Setenv(key, "")
	}
	if cfg, err := LoadPublicReviewerIngress(); err != nil || cfg.Addr != "" {
		t.Fatal("an unconfigured reviewer listener was enabled")
	}
	t.Setenv("MYCHEF_PUBLIC_REVIEWER_ADDR", "127.0.0.1:18383")
	if _, err := LoadPublicReviewerIngress(); err == nil {
		t.Fatal("an unconfigured Access policy was accepted")
	}
	t.Setenv("MYCHEF_PUBLIC_REVIEWER_ACCESS_TEAM", "mychef-fixture")
	t.Setenv("MYCHEF_PUBLIC_REVIEWER_ACCESS_AUD", "fixture-reviewer-app")
	t.Setenv("MYCHEF_PUBLIC_REVIEWER_ACCESS_CLIENT_ID", "fixture-site-worker.access")
	for _, address := range []string{"0.0.0.0:18383", ":18383", "localhost:18383", "192.0.2.1:18383", "[::]:18383", "127.0.0.1:0"} {
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_ADDR", address)
		if _, err := LoadPublicReviewerIngress(); err == nil {
			t.Fatalf("unsafe or unpinned listener %s was accepted", address)
		}
	}
	t.Setenv("MYCHEF_PUBLIC_REVIEWER_ADDR", "127.0.0.1:18383")
	if cfg, err := LoadPublicReviewerIngress(); err != nil || cfg.Addr != "127.0.0.1:18383" {
		t.Fatal("the explicitly configured loopback reviewer listener was refused")
	}
	t.Setenv("MYCHEF_PUBLIC_REVIEWER_CONTROL_SOCKET", "/var/run/mychef/public-reviewer.sock")
	t.Setenv("MYCHEF_PUBLIC_REVIEWER_ACCOUNT_ID", "71")
	t.Setenv("MYCHEF_PUBLIC_REVIEWER_ACCOUNT_INSTANCE", "invalid")
	if _, err := LoadPublicReviewerIngress(); err == nil {
		t.Fatal("reviewer control accepted an incomplete account")
	}
	t.Setenv("MYCHEF_PUBLIC_REVIEWER_ACCOUNT_INSTANCE", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if cfg, err := LoadPublicReviewerIngress(); err != nil || cfg.AccountID != 71 {
		t.Fatal("reviewer control rejected the configured fixture account", err)
	}
}
