package config

import "testing"

func TestPublicReviewerUnixIngressIsOptInAndExclusive(t *testing.T) {
	environment := []string{
		"MYCHEF_PUBLIC_REVIEWER_TRANSPORT",
		"MYCHEF_PUBLIC_REVIEWER_UNIX_SOCKET",
		"MYCHEF_PUBLIC_REVIEWER_RELAY_UID",
		"MYCHEF_PUBLIC_REVIEWER_RELAY_GID",
		"MYCHEF_PUBLIC_REVIEWER_OPERATOR_UID",
		"MYCHEF_PUBLIC_REVIEWER_OPERATOR_GID",
		"MYCHEF_PUBLIC_REVIEWER_ADDR",
		"MYCHEF_PUBLIC_REVIEWER_ACCESS_TEAM",
		"MYCHEF_PUBLIC_REVIEWER_ACCESS_AUD",
		"MYCHEF_PUBLIC_REVIEWER_ACCESS_CLIENT_ID",
		"MYCHEF_PUBLIC_REVIEWER_CONTROL_SOCKET",
		"MYCHEF_PUBLIC_REVIEWER_ACCOUNT_ID",
		"MYCHEF_PUBLIC_REVIEWER_ACCOUNT_INSTANCE",
	}
	for _, key := range environment {
		t.Setenv(key, "")
	}
	if cfg, err := LoadPublicReviewerIngress(); err != nil || cfg.AccountID != 0 || cfg.Addr != "" || cfg.Unix != nil {
		t.Fatalf("unconfigured listener should stay off: %v", err)
	}

	setUnix := func(t *testing.T) {
		t.Helper()
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_TRANSPORT", "unix")
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_UNIX_SOCKET", "/run/mychef-reviewer/reviewer.sock")
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_CONTROL_SOCKET", "/run/mychef-reviewer/control.sock")
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_RELAY_UID", "986")
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_RELAY_GID", "985")
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_OPERATOR_UID", "987")
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_OPERATOR_GID", "984")
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_ACCOUNT_ID", "71")
		t.Setenv("MYCHEF_PUBLIC_REVIEWER_ACCOUNT_INSTANCE", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	}
	t.Run("explicit closed local transport", func(t *testing.T) {
		setUnix(t)
		cfg, err := LoadPublicReviewerIngress()
		if err != nil {
			t.Fatalf("explicit Unix reviewer configuration refused: %v", err)
		}
		want := PublicReviewerUnixIngress{
			Socket:   "/run/mychef-reviewer/reviewer.sock",
			Relay:    PublicReviewerPeer{UID: 986, GID: 985},
			Operator: PublicReviewerPeer{UID: 987, GID: 984},
		}
		if cfg.Unix == nil || *cfg.Unix != want || cfg.Addr != "" || cfg.AccountID != 71 {
			t.Fatal("Unix mode selected the wrong listener, peers or account")
		}
	})

	rejections := []struct{ name, key, value string }{
		{"missing transport opt-in", "MYCHEF_PUBLIC_REVIEWER_TRANSPORT", ""},
		{"unknown transport", "MYCHEF_PUBLIC_REVIEWER_TRANSPORT", "invalid"},
		{"TCP listener", "MYCHEF_PUBLIC_REVIEWER_ADDR", "127.0.0.1:18383"},
		{"Access team", "MYCHEF_PUBLIC_REVIEWER_ACCESS_TEAM", "fixture"},
		{"Access audience", "MYCHEF_PUBLIC_REVIEWER_ACCESS_AUD", "fixture"},
		{"Access service", "MYCHEF_PUBLIC_REVIEWER_ACCESS_CLIENT_ID", "fixture"},
		{"abstract address", "MYCHEF_PUBLIC_REVIEWER_UNIX_SOCKET", "@reviewer"},
		{"ambiguous address", "MYCHEF_PUBLIC_REVIEWER_UNIX_SOCKET", "/run/mychef-reviewer/../reviewer.sock"},
		{"shared control address", "MYCHEF_PUBLIC_REVIEWER_CONTROL_SOCKET", "/run/mychef-reviewer/reviewer.sock"},
		{"indefinite peer UID", "MYCHEF_PUBLIC_REVIEWER_RELAY_UID", ""},
		{"root relay", "MYCHEF_PUBLIC_REVIEWER_RELAY_UID", "0"},
		{"out of range GID", "MYCHEF_PUBLIC_REVIEWER_RELAY_GID", "4294967296"},
		{"shared peer identity", "MYCHEF_PUBLIC_REVIEWER_OPERATOR_UID", "986"},
		{"shared peer group", "MYCHEF_PUBLIC_REVIEWER_OPERATOR_GID", "985"},
		{"absent account", "MYCHEF_PUBLIC_REVIEWER_ACCOUNT_ID", ""},
	}
	for _, item := range rejections {
		t.Run(item.name, func(t *testing.T) {
			setUnix(t)
			t.Setenv(item.key, item.value)
			if _, err := LoadPublicReviewerIngress(); err == nil {
				t.Fatal("unsafe reviewer ingress configuration accepted")
			}
		})
	}
}
