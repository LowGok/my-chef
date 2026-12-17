package billing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PlayIntegrityConfig comes from the approved release and protected
// playintegrity service credential, never from a purchase request.
type PlayIntegrityConfig struct {
	Package      string
	VersionCode  int64
	Certificates [][sha256.Size]byte
	Scope        [sha256.Size]byte
	AccessToken  func(context.Context) (string, error)
}

type PlayIntegrityVerifier struct {
	cfg             PlayIntegrityConfig
	client          *http.Client
	authorityDigest [sha256.Size]byte
}

func NewPlayIntegrityVerifier(cfg PlayIntegrityConfig, client *http.Client) (*PlayIntegrityVerifier, error) {
	if cfg.Package != AppSandboxBundle || cfg.VersionCode <= 0 || cfg.Scope == ([sha256.Size]byte{}) ||
		len(cfg.Certificates) == 0 || cfg.AccessToken == nil {
		return nil, ErrPurchaseBinding
	}
	for _, certificate := range cfg.Certificates {
		if certificate == ([sha256.Size]byte{}) {
			return nil, ErrPurchaseBinding
		}
	}
	cfg.Certificates = slices.Clone(cfg.Certificates)
	slices.SortFunc(cfg.Certificates, func(a, b [sha256.Size]byte) int { return bytes.Compare(a[:], b[:]) })
	cfg.Certificates = slices.Compact(cfg.Certificates)
	authority := binary.BigEndian.AppendUint64(nil, uint64(cfg.VersionCode))
	for _, certificate := range cfg.Certificates {
		authority = append(authority, certificate[:]...)
	}
	transport := http.DefaultTransport
	if client != nil && client.Transport != nil {
		transport = client.Transport
	}
	return &PlayIntegrityVerifier{cfg: cfg, authorityDigest: sha256.Sum256(authority), client: &http.Client{Transport: transport, Timeout: 4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (v *PlayIntegrityVerifier) verifyLaunch(ctx context.Context, token, requestHash string, issued, expires time.Time, clock func() time.Time) error {
	const maxTokenBytes = 16 << 10
	if len(token) == 0 || len(token) > maxTokenBytes || strings.ContainsAny(token, " \t\r\n") {
		return ErrPurchaseBinding
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	bearer, err := v.cfg.AccessToken(ctx)
	if err != nil || !validPlayBearer(bearer) {
		return ErrStoreUnavailable
	}
	encoded, err := json.Marshal(struct {
		Token string `json:"integrity_token"`
	}{token})
	if err != nil {
		return ErrStoreUnavailable
	}
	defer clear(encoded)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://playintegrity.googleapis.com/v1/"+v.cfg.Package+":decodeIntegrityToken", bytes.NewReader(encoded))
	if err != nil {
		return ErrStoreUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	// Keep the app and checkout writers free during DNS and the TLS handshake.
	// The exact first HTTP write rechecks authority and holds it through send.
	req = req.WithContext(context.WithValue(req.Context(), providerAdmissionAtWriteKey{}, true))
	res, err := submitProviderRequest(v.client, req)
	if err != nil {
		return ErrStoreUnavailable
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return ErrStoreUnavailable
	}
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	defer clear(raw)
	var reply struct {
		Payload struct {
			Request struct {
				Package   string `json:"requestPackageName"`
				Hash      string `json:"requestHash"`
				Timestamp string `json:"timestampMillis"`
			} `json:"requestDetails"`
			App struct {
				Package      string   `json:"packageName"`
				Recognition  string   `json:"appRecognitionVerdict"`
				Version      string   `json:"versionCode"`
				Certificates []string `json:"certificateSha256Digest"`
			} `json:"appIntegrity"`
		} `json:"tokenPayloadExternal"`
	}
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &reply) != nil {
		return ErrStoreUnavailable
	}
	details, app := reply.Payload.Request, reply.Payload.App
	at := clock()
	millis, err := strconv.ParseInt(details.Timestamp, 10, 64)
	if err != nil || strconv.FormatInt(millis, 10) != details.Timestamp ||
		millis < issued.UnixMilli() || millis > at.Add(5*time.Second).UnixMilli() ||
		millis >= expires.UnixMilli() || !at.Before(expires) ||
		details.Package != v.cfg.Package || details.Hash != requestHash ||
		app.Package != v.cfg.Package || app.Recognition != "PLAY_RECOGNIZED" ||
		app.Version != strconv.FormatInt(v.cfg.VersionCode, 10) || len(app.Certificates) == 0 {
		return ErrPurchaseBinding
	}
	for _, encoded := range app.Certificates {
		digest, ok := decodePlayIntegrityDigest(encoded)
		if !ok {
			return ErrPurchaseBinding
		}
		trusted := false
		for _, approved := range v.cfg.Certificates {
			trusted = trusted || digest == approved
		}
		if !trusted {
			return ErrPurchaseBinding
		}
	}
	return nil
}

func decodePlayIntegrityDigest(encoded string) ([sha256.Size]byte, bool) {
	var digest [sha256.Size]byte
	if len(encoded) != base64.RawURLEncoding.EncodedLen(len(digest)) && len(encoded) != base64.URLEncoding.EncodedLen(len(digest)) {
		return digest, false
	}
	encoding := base64.RawURLEncoding
	if strings.HasSuffix(encoded, "=") {
		encoding = base64.URLEncoding
	}
	p, err := encoding.Strict().DecodeString(encoded)
	if err != nil || len(p) != len(digest) || encoding.EncodeToString(p) != encoded {
		return digest, false
	}
	copy(digest[:], p)
	return digest, true
}
