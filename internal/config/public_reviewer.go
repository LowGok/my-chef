package config

import (
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"strconv"
)

type PublicReviewerIngress struct {
	Addr            string
	AccessTeam      string
	AccessAudience  string
	AccessServiceID string
	ControlSocket   string
	AccountID       int64
	AccountInstance string
}

func LoadPublicReviewerIngress() (PublicReviewerIngress, error) {
	cfg := PublicReviewerIngress{
		Addr:            os.Getenv("MYCHEF_PUBLIC_REVIEWER_ADDR"),
		AccessTeam:      os.Getenv("MYCHEF_PUBLIC_REVIEWER_ACCESS_TEAM"),
		AccessAudience:  os.Getenv("MYCHEF_PUBLIC_REVIEWER_ACCESS_AUD"),
		AccessServiceID: os.Getenv("MYCHEF_PUBLIC_REVIEWER_ACCESS_CLIENT_ID"),
		ControlSocket:   os.Getenv("MYCHEF_PUBLIC_REVIEWER_CONTROL_SOCKET"),
		AccountInstance: os.Getenv("MYCHEF_PUBLIC_REVIEWER_ACCOUNT_INSTANCE"),
	}
	accountID := os.Getenv("MYCHEF_PUBLIC_REVIEWER_ACCOUNT_ID")
	if cfg == (PublicReviewerIngress{}) && accountID == "" {
		return cfg, nil
	}
	address, err := netip.ParseAddrPort(cfg.Addr)
	if err != nil || !address.Addr().IsLoopback() || address.Addr().Zone() != "" || address.Port() == 0 {
		return cfg, errors.New("public reviewer ingress requires a literal loopback address and port")
	}
	if cfg.AccessTeam == "" || cfg.AccessAudience == "" || cfg.AccessServiceID == "" {
		return cfg, errors.New("public reviewer ingress requires a pinned Access team, audience and service identity")
	}
	if cfg.ControlSocket != "" || accountID != "" || cfg.AccountInstance != "" {
		account, accountErr := strconv.ParseInt(accountID, 10, 64)
		instance, instanceErr := hex.DecodeString(cfg.AccountInstance)
		if cfg.ControlSocket == "" || accountErr != nil || account <= 0 || instanceErr != nil || len(instance) != 16 {
			return cfg, errors.New("public reviewer control requires a socket and one exact reviewer account")
		}
		cfg.AccountID = account
	}
	return cfg, nil
}
