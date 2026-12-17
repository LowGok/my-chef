package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/LowGok/my-chef/internal/billing"
	"github.com/LowGok/my-chef/internal/config"
	httpapi "github.com/LowGok/my-chef/internal/http"
	"github.com/LowGok/my-chef/internal/store"
)

const publicSubscriberApp = "dev.mychef.app"
const publicSubscriberAppleRecord int64 = 6838474400
const publicSubscriberAppleRootPin = "63343abfb89a6a03ebb57e9b3f5fa7be7c4f5c756f3017b3a8c488c3653e9179"

var (
	errPublicSubscriberConfig    = errors.New("invalid public subscriber recovery configuration")
	errPublicAppleCheckoutConfig = errors.New("invalid public Apple checkout configuration")
	errPublicPlayCheckoutConfig  = errors.New("invalid public Play checkout configuration")
	publicSubscriberAppleGroup   = regexp.MustCompile(`^[0-9]{1,32}$`)
	publicSubscriberAppleProduct = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	publicSubscriberBearer       = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)
)

type publicSubscriberSettings struct {
	App         string `json:"app"`
	Environment string `json:"environment"`
	Apple       struct {
		AppRecord          int64                       `json:"app_record"`
		Issuer             string                      `json:"issuer_id"`
		KeyID              string                      `json:"key_id"`
		Group              string                      `json:"subscription_group_id"`
		Monthly            string                      `json:"monthly_product"`
		Annual             string                      `json:"annual_product"`
		PrivateKey         string                      `json:"private_key_pem"`
		HistoricalProducts map[string]billing.Interval `json:"historical_products,omitempty"`
		Reconcile          bool                        `json:"reconcile,omitempty"`
		Checkout           jsontext.Value              `json:"checkout,omitempty"`
	} `json:"apple"`
	Play struct {
		Product   string                `json:"product"`
		Monthly   string                `json:"monthly_base_plan"`
		Annual    string                `json:"annual_base_plan"`
		TokenFile string                `json:"publisher_token_file"`
		InboxKey  string                `json:"inbox_key"`
		RTDN      *publicSubscriberRTDN `json:"rtdn,omitempty"`
		Checkout  jsontext.Value        `json:"checkout,omitempty"`
	} `json:"play"`
}

type publicSubscriberRTDN struct {
	Project      string `json:"project"`
	Subscription string `json:"subscription"`
	TokenFile    string `json:"token_file"`
}

type publicAppleCheckoutSettings struct {
	AppID           string `json:"app_id"`
	AttestedVersion string `json:"attested_version"`
	Revision        int64  `json:"revision"`
	Scope           string `json:"scope_sha256"`
}

type publicPlayCheckoutSettings struct {
	Revision      int64    `json:"revision"`
	VersionCode   int64    `json:"version_code"`
	ProjectNumber int64    `json:"project_number"`
	Scope         string   `json:"scope_sha256"`
	Certificates  []string `json:"signing_certificates_sha256"`
	TokenFile     string   `json:"integrity_token_file"`
}

func loadPublicSubscriberStores(path, pin string, ingress config.PublicReviewerIngress) (map[billing.Store]httpapi.PublicSubscriberStore, error) {
	if path == "" && pin == "" {
		return nil, nil
	}
	if len(pin) != 2*sha256.Size || ingress.Addr == "" || ingress.AccessTeam == "" || ingress.AccessAudience == "" || ingress.AccessServiceID == "" {
		return nil, errPublicSubscriberConfig
	}
	raw, err := readPublicSubscriberFile(path)
	if err != nil {
		return nil, errPublicSubscriberConfig
	}
	defer clear(raw)
	hash := sha256.Sum256(raw)
	var settings publicSubscriberSettings
	if hex.EncodeToString(hash[:]) != pin || !decodePublicSubscriberSettings(raw, &settings) ||
		settings.App != publicSubscriberApp || settings.Environment != "production" || settings.Apple.AppRecord != publicSubscriberAppleRecord ||
		!publicSubscriberAppleGroup.MatchString(settings.Apple.Group) || !publicSubscriberAppleProduct.MatchString(settings.Apple.Monthly) ||
		!publicSubscriberAppleProduct.MatchString(settings.Apple.Annual) || settings.Apple.Monthly == settings.Apple.Annual ||
		!filepath.IsAbs(settings.Play.TokenFile) || filepath.Clean(settings.Play.TokenFile) != settings.Play.TokenFile || settings.Play.TokenFile == path {
		return nil, errPublicSubscriberConfig
	}
	if rtdn := settings.Play.RTDN; rtdn != nil && rtdn.TokenFile == path {
		return nil, errPublicSubscriberConfig
	}
	sellers, err := settings.providers()
	if err != nil {
		return nil, err
	}
	apple := sellers[billing.Apple]
	appleCheckout, appleErr := settings.appleCheckout()
	apple.AppleCheckout = appleCheckout
	sellers[billing.Apple] = apple
	play := sellers[billing.Play]
	playCheckout, playErr := settings.playCheckout(path)
	play.PlayCheckout = playCheckout
	sellers[billing.Play] = play
	return sellers, errors.Join(appleErr, playErr)
}

// Isolate a malformed optional Apple checkout value without weakening the
// strict provider envelope. The approved hash always covers the original file.
func decodePublicSubscriberSettings(raw []byte, settings *publicSubscriberSettings) bool {
	if json.Unmarshal(raw, settings, json.RejectUnknownMembers(true)) == nil {
		return true
	}
	appleStart, appleEnd, ok := subscriberMemberSpan(raw, "apple")
	if !ok {
		return false
	}
	valueStart, valueEnd, ok := subscriberMemberSpan(raw[appleStart:appleEnd], "checkout")
	if !ok {
		return false
	}
	// A null sentinel preserves the optional field's error path. Strictly
	// decode everything outside that exact value, including duplicate names.
	sanitized := append(make([]byte, 0, len(raw)+4), raw[:appleStart+valueStart]...)
	sanitized = append(sanitized, "null"...)
	sanitized = append(sanitized, raw[appleStart+valueEnd:]...)
	defer clear(sanitized)
	*settings = publicSubscriberSettings{}
	return json.Unmarshal(sanitized, settings, json.RejectUnknownMembers(true)) == nil
}

func subscriberMemberSpan(raw []byte, member string) (start, end int64, ok bool) {
	// Use a permissive scan only to find the byte range to remove. The
	// resulting envelope is decoded separately with duplicate names refused.
	reader := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true))
	if token, err := reader.ReadToken(); err != nil || token.Kind() != '{' {
		return 0, 0, false
	}
	for reader.PeekKind() != '}' {
		name, err := reader.ReadToken()
		if err != nil {
			return 0, 0, false
		}
		match := name.String() == member
		value, err := reader.ReadValue()
		if err != nil {
			return 0, 0, false
		}
		if match {
			if ok {
				return 0, 0, false
			}
			end = reader.InputOffset()
			start, ok = end-int64(len(value)), true
		}
	}
	return start, end, ok
}

func (s publicSubscriberSettings) appleCheckout() (*httpapi.PublicAppleCheckoutBinding, error) {
	if len(s.Apple.Checkout) == 0 {
		return nil, nil
	}
	var selected publicAppleCheckoutSettings
	if json.Unmarshal(s.Apple.Checkout, &selected, json.RejectUnknownMembers(true)) != nil {
		return nil, errPublicAppleCheckoutConfig
	}
	scope, ok := publicCheckoutDigest(selected.Scope)
	if !ok || billing.ValidatePublicAppleCheckoutBinding(selected.AppID, selected.AttestedVersion, selected.Revision, scope) != nil {
		return nil, errPublicAppleCheckoutConfig
	}
	return &httpapi.PublicAppleCheckoutBinding{AppID: selected.AppID, AttestedVersion: selected.AttestedVersion, Group: s.Apple.Group,
		Revision: selected.Revision, Scope: scope}, nil
}

func (s publicSubscriberSettings) providers() (map[billing.Store]httpapi.PublicSubscriberStore, error) {
	inboxKey, err := base64.StdEncoding.Strict().DecodeString(s.Play.InboxKey)
	defer clear(inboxKey)
	if err != nil || len(inboxKey) != 32 || [32]byte(inboxKey) == ([32]byte{}) ||
		base64.StdEncoding.EncodeToString(inboxKey) != s.Play.InboxKey {
		return nil, errPublicSubscriberConfig
	}
	key, roots, err := publicSubscriberAppleTrust(s.Apple.PrivateKey)
	if err != nil {
		return nil, errPublicSubscriberConfig
	}
	var notifications *billing.PlayPull
	if rtdn := s.Play.RTDN; rtdn != nil {
		if !filepath.IsAbs(rtdn.TokenFile) || filepath.Clean(rtdn.TokenFile) != rtdn.TokenFile || rtdn.TokenFile == s.Play.TokenFile {
			return nil, errPublicSubscriberConfig
		}
		notifications, err = billing.NewPlayPull(billing.PlayPullConfig{
			Package: publicSubscriberApp, Project: rtdn.Project, Subscription: rtdn.Subscription,
			AccessToken: publicSubscriberPlayAccess(rtdn.TokenFile, time.Now),
		}, nil)
		if err != nil {
			return nil, errPublicSubscriberConfig
		}
	}
	apple, err := billing.NewAppleProvider(billing.AppleConfig{
		BundleID: publicSubscriberApp, GroupID: s.Apple.Group, Issuer: s.Apple.Issuer, KeyID: s.Apple.KeyID,
		AppAppleID: publicSubscriberAppleRecord, Environment: billing.Production, Key: key, Roots: roots,
		Products:           map[string]billing.Interval{s.Apple.Monthly: billing.Monthly, s.Apple.Annual: billing.Annual},
		HistoricalProducts: s.Apple.HistoricalProducts,
	}, nil, nil)
	if err != nil {
		return nil, errPublicSubscriberConfig
	}
	play, err := billing.NewPlayProvider(billing.PlayConfig{
		Package: publicSubscriberApp, Product: s.Play.Product, MonthlyBasePlan: s.Play.Monthly, AnnualBasePlan: s.Play.Annual,
		Environment: billing.Production, AccessToken: publicSubscriberPlayAccess(s.Play.TokenFile, time.Now),
	}, nil, nil)
	if err != nil {
		return nil, errPublicSubscriberConfig
	}
	return map[billing.Store]httpapi.PublicSubscriberStore{
		billing.Apple: {Provider: apple, ReconcileApple: s.Apple.Reconcile, Offers: []billing.Offer{
			{Store: billing.Apple, Environment: billing.Production, App: publicSubscriberApp, Product: s.Apple.Monthly, Interval: billing.Monthly},
			{Store: billing.Apple, Environment: billing.Production, App: publicSubscriberApp, Product: s.Apple.Annual, Interval: billing.Annual},
		}},
		billing.Play: {Provider: play, InboxKey: [32]byte(inboxKey), PlayNotifications: notifications, Offers: []billing.Offer{
			{Store: billing.Play, Environment: billing.Production, App: publicSubscriberApp, Product: s.Play.Product, BasePlan: s.Play.Monthly, Interval: billing.Monthly},
			{Store: billing.Play, Environment: billing.Production, App: publicSubscriberApp, Product: s.Play.Product, BasePlan: s.Play.Annual, Interval: billing.Annual},
		}},
	}, nil
}

func (s publicSubscriberSettings) playCheckout(settingsFile string) (*httpapi.PublicPlayCheckout, error) {
	if len(s.Play.Checkout) == 0 {
		return nil, nil
	}
	var selected publicPlayCheckoutSettings
	if json.Unmarshal(s.Play.Checkout, &selected, json.RejectUnknownMembers(true)) != nil ||
		selected.Revision <= 0 || selected.ProjectNumber <= 0 {
		return nil, errPublicPlayCheckoutConfig
	}
	integrityFile, err := publicSubscriberCredentialLocation(selected.TokenFile)
	if err != nil {
		return nil, errPublicPlayCheckoutConfig
	}
	otherFiles := []string{settingsFile, s.Play.TokenFile}
	if s.Play.RTDN != nil {
		otherFiles = append(otherFiles, s.Play.RTDN.TokenFile)
	}
	for _, path := range otherFiles {
		location, err := publicSubscriberCredentialLocation(path)
		if err != nil || integrityFile == location {
			return nil, errPublicPlayCheckoutConfig
		}
	}
	scope, ok := publicCheckoutDigest(selected.Scope)
	if !ok {
		return nil, errPublicPlayCheckoutConfig
	}
	certificates := make([][sha256.Size]byte, 0, len(selected.Certificates))
	seen := make(map[[sha256.Size]byte]bool, len(selected.Certificates))
	for _, encoded := range selected.Certificates {
		certificate, ok := publicCheckoutDigest(encoded)
		if !ok || seen[certificate] {
			return nil, errPublicPlayCheckoutConfig
		}
		seen[certificate] = true
		certificates = append(certificates, certificate)
	}
	integrity, err := billing.NewPlayIntegrityVerifier(billing.PlayIntegrityConfig{
		Package: publicSubscriberApp, VersionCode: selected.VersionCode, Certificates: certificates, Scope: scope,
		AccessToken: publicSubscriberPlayAccess(integrityFile, time.Now),
	}, nil)
	if err != nil {
		return nil, errPublicPlayCheckoutConfig
	}
	return &httpapi.PublicPlayCheckout{
		Integrity: integrity, Revision: selected.Revision, CloudProjectNumber: selected.ProjectNumber,
		StatusCache: billing.NewAndroidAttestationCache(),
	}, nil
}

// Resolve the parent directory without opening the credential. The protected
// reader opens the leaf without following symlinks and supports atomic rotation.
func publicSubscriberCredentialLocation(path string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", errPublicPlayCheckoutConfig
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", errPublicPlayCheckoutConfig
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func publicCheckoutDigest(encoded string) ([sha256.Size]byte, bool) {
	var digest [sha256.Size]byte
	if len(encoded) != hex.EncodedLen(len(digest)) {
		return digest, false
	}
	n, err := hex.Decode(digest[:], []byte(encoded))
	if err != nil || n != len(digest) || digest == ([sha256.Size]byte{}) || hex.EncodeToString(digest[:]) != encoded {
		return [sha256.Size]byte{}, false
	}
	return digest, true
}

func publicSubscriberAppleTrust(privateKey string) (*ecdsa.PrivateKey, *x509.CertPool, error) {
	keyBytes := []byte(privateKey)
	defer clear(keyBytes)
	block, trailing := pem.Decode(keyBytes)
	if block == nil || block.Type != "PRIVATE KEY" || len(block.Headers) != 0 || len(bytes.TrimSpace(trailing)) != 0 {
		return nil, nil, errPublicSubscriberConfig
	}
	defer clear(block.Bytes)
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(*ecdsa.PrivateKey)
	if err != nil || !ok || key.Curve != elliptic.P256() {
		return nil, nil, errPublicSubscriberConfig
	}
	der, err := base64.StdEncoding.Strict().DecodeString(publicSubscriberAppleRootG3DER)
	hash := sha256.Sum256(der)
	if err != nil || hex.EncodeToString(hash[:]) != publicSubscriberAppleRootPin {
		return nil, nil, errPublicSubscriberConfig
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil || !cert.IsCA || cert.CheckSignatureFrom(cert) != nil {
		return nil, nil, errPublicSubscriberConfig
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return key, roots, nil
}

func publicSubscriberPlayAccess(path string, now func() time.Time) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if ctx.Err() != nil {
			return "", billing.ErrStoreUnavailable
		}
		raw, err := readPublicSubscriberFile(path)
		if err != nil {
			return "", billing.ErrStoreUnavailable
		}
		defer clear(raw)
		var token struct {
			Value   string `json:"access_token"`
			Expires int64  `json:"expires_unix"`
		}
		if json.Unmarshal(raw, &token, json.RejectUnknownMembers(true)) != nil {
			return "", billing.ErrStoreUnavailable
		}
		at, expiry := now(), time.Unix(token.Expires, 0)
		if len(token.Value) < 24 || len(token.Value) > 4096 || !publicSubscriberBearer.MatchString(token.Value) ||
			!expiry.After(at) || expiry.After(at.Add(time.Hour)) || ctx.Err() != nil {
			return "", billing.ErrStoreUnavailable
		}
		return token.Value, nil
	}
}

// Match the existing private billing credential boundary. A protected token
// file can be atomically replaced by the operator without restarting MyChef.
func readPublicSubscriberFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errPublicSubscriberConfig
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, errPublicSubscriberConfig
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = syscall.Close(fd)
		return nil, errPublicSubscriberConfig
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || (info.Mode().Perm() != 0600 && info.Mode().Perm() != 0400) {
		return nil, errPublicSubscriberConfig
	}
	identity, ok := info.Sys().(*syscall.Stat_t)
	if !ok || identity.Nlink != 1 || int(identity.Uid) != os.Geteuid() {
		return nil, errPublicSubscriberConfig
	}
	const limit = 8 << 10
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) == 0 || len(raw) > limit {
		clear(raw)
		return nil, errPublicSubscriberConfig
	}
	return raw, nil
}

func startPublicSubscriberRuntime(ctx context.Context, primary *store.Store, journal *store.LifecycleJournal, sellers map[billing.Store]httpapi.PublicSubscriberStore) (*httpapi.PublicSubscriberBilling, error) {
	if sellers == nil {
		return nil, nil
	}
	return httpapi.NewPublicSubscriberBilling(ctx, primary, journal, sellers)
}

// Apple Root CA - G3, carried forward from the reviewed billing provider.
const publicSubscriberAppleRootG3DER = "MIICQzCCAcmgAwIBAgIILcX8iNLFS5UwCgYIKoZIzj0EAwMwZzEbMBkGA1UEAwwSQXBwbGUgUm9v" +
	"dCBDQSAtIEczMSYwJAYDVQQLDB1BcHBsZSBDZXJ0aWZpY2F0aW9uIEF1dGhvcml0eTETMBEGA1UE" +
	"CgwKQXBwbGUgSW5jLjELMAkGA1UEBhMCVVMwHhcNMTQwNDMwMTgxOTA2WhcNMzkwNDMwMTgxOTA2" +
	"WjBnMRswGQYDVQQDDBJBcHBsZSBSb290IENBIC0gRzMxJjAkBgNVBAsMHUFwcGxlIENlcnRpZmlj" +
	"YXRpb24gQXV0aG9yaXR5MRMwEQYDVQQKDApBcHBsZSBJbmMuMQswCQYDVQQGEwJVUzB2MBAGByqG" +
	"SM49AgEGBSuBBAAiA2IABJjpLz1AcqTtkyJygRMc3RCV8cWjTnHcFBbZDuWmBSp3ZHtfTjjTuxxE" +
	"tX/1H7YyYl3J6YRbTzBPEVoA/VhYDKX1DyxNB0cTddqXl5dvMVztK517IDvYuVTZXpmkOlEKMaNC" +
	"MEAwHQYDVR0OBBYEFLuw3qFYM4iapIqZ3r6966/ayySrMA8GA1UdEwEB/wQFMAMBAf8wDgYDVR0P" +
	"AQH/BAQDAgEGMAoGCCqGSM49BAMDA2gAMGUCMQCD6cHEFl4aXTQY2e3v9GwOAEZLuN+yRhHFD/3m" +
	"eoyhpmvOwgPUnPWTxnS4at+qIxUCMG1mihDK1A3UT82NQz60imOlM27jbdoXt2QfyFMm+YhidDkL" +
	"F1vLUagM6BgD56KyKA=="
