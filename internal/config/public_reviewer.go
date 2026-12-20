package config

import (
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type PublicReviewerIngress struct {
	Addr            string
	AccessTeam      string
	AccessAudience  string
	AccessServiceID string
	ControlSocket   string
	AccountID       int64
	AccountInstance string
	Unix            *PublicReviewerUnixIngress
}

type PublicReviewerUnixIngress struct {
	Socket   string
	Relay    PublicReviewerPeer
	Operator PublicReviewerPeer
}

type PublicReviewerPeer struct {
	UID uint32
	GID uint32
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
	transport := os.Getenv("MYCHEF_PUBLIC_REVIEWER_TRANSPORT")
	unixSocket := os.Getenv("MYCHEF_PUBLIC_REVIEWER_UNIX_SOCKET")
	relayUID := os.Getenv("MYCHEF_PUBLIC_REVIEWER_RELAY_UID")
	relayGID := os.Getenv("MYCHEF_PUBLIC_REVIEWER_RELAY_GID")
	operatorUID := os.Getenv("MYCHEF_PUBLIC_REVIEWER_OPERATOR_UID")
	operatorGID := os.Getenv("MYCHEF_PUBLIC_REVIEWER_OPERATOR_GID")
	if transport == "unix" {
		if cfg.Addr != "" || cfg.AccessTeam != "" || cfg.AccessAudience != "" || cfg.AccessServiceID != "" {
			return PublicReviewerIngress{}, errors.New("Unix reviewer ingress is exclusive of TCP and Access settings")
		}
		if !isReviewerSocketPath(unixSocket) || !isReviewerSocketPath(cfg.ControlSocket) || unixSocket == cfg.ControlSocket {
			return PublicReviewerIngress{}, errors.New("Unix reviewer ingress requires distinct absolute data and control socket paths")
		}
		relay, relayOK := parsePublicReviewerPeer(relayUID, relayGID)
		operator, operatorOK := parsePublicReviewerPeer(operatorUID, operatorGID)
		if !relayOK || !operatorOK || relay.UID == operator.UID || relay.GID == operator.GID {
			return PublicReviewerIngress{}, errors.New("Unix reviewer ingress requires distinct non-root relay and operator UIDs and GIDs")
		}
		account, ok := parsePublicReviewerAccount(accountID, cfg.AccountInstance)
		if !ok {
			return PublicReviewerIngress{}, errors.New("Unix reviewer ingress requires one exact reviewer account")
		}
		cfg.Unix = &PublicReviewerUnixIngress{Socket: unixSocket, Relay: relay, Operator: operator}
		cfg.AccountID = account
		return cfg, nil
	}
	if transport != "" || unixSocket != "" || relayUID != "" || relayGID != "" || operatorUID != "" || operatorGID != "" {
		return PublicReviewerIngress{}, errors.New("Unix reviewer settings require an explicit Unix reviewer transport")
	}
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
		account, ok := parsePublicReviewerAccount(accountID, cfg.AccountInstance)
		if cfg.ControlSocket == "" || !ok {
			return cfg, errors.New("public reviewer control requires a socket and one exact reviewer account")
		}
		cfg.AccountID = account
	}
	return cfg, nil
}

func parsePublicReviewerAccount(id, incarnation string) (int64, bool) {
	account, err := strconv.ParseInt(id, 10, 64)
	instance, instanceErr := hex.DecodeString(incarnation)
	return account, err == nil && account > 0 && instanceErr == nil && len(instance) == 16
}

func isReviewerSocketPath(path string) bool {
	// Linux leaves one byte for the pathname terminator in sockaddr_un.sun_path.
	return len(path) <= 107 && filepath.IsAbs(path) && filepath.Clean(path) == path &&
		path != "/" && !strings.ContainsRune(path, 0)
}

func parsePublicReviewerPeer(uidText, gidText string) (PublicReviewerPeer, bool) {
	// Linux reserves the all-ones value. Ask for usable non-root identities.
	uid, uidErr := strconv.ParseUint(uidText, 10, 32)
	gid, gidErr := strconv.ParseUint(gidText, 10, 32)
	const unset = 1<<32 - 1
	peer := PublicReviewerPeer{UID: uint32(uid), GID: uint32(gid)}
	return peer, uidErr == nil && gidErr == nil && uid > 0 && uid < unset && gid > 0 && gid < unset
}
