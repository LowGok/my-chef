package auth

import (
	"context"
	"crypto/sha256"
	"strings"
	"time"

	"github.com/LowGok/my-chef/internal/store"
)

const (
	appleAppAttestTestFlightCategory = 2
	appleAppAttestAppStoreCategory   = 4
)

type AppleReminderBuild struct {
	Lane          string
	Category      uint32
	BundleVersion string
	Artifact      [32]byte
}

// NewAppleReminderVerifier binds a production App Attest app identifier to
// reviewed signed build receipts. A valid signature alone cannot authorize an
// older assertion that omits its signing category or bundle version.
func NewAppleReminderVerifier(settings *store.ReminderSettings, appID string, builds []AppleReminderBuild) (store.AppleReminderVerifier, error) {
	core, err := NewAppAttestVerifier(appID, true)
	if err != nil {
		return nil, err
	}
	return newAppleReminderVerifier(settings, core, builds, time.Now)
}

func newAppleReminderVerifier(settings *store.ReminderSettings, core *AppAttestVerifier, builds []AppleReminderBuild, now func() time.Time) (store.AppleReminderVerifier, error) {
	if settings == nil || core == nil || core.aaguid != appAttestProductionAAGUID || len(builds) == 0 || now == nil {
		return nil, ErrAppAttest
	}
	approved := make(map[AppAttestRelease]AppleReminderBuild, len(builds))
	for _, build := range builds {
		if (build.Lane != "app" && build.Lane != store.PublicNativeLane) ||
			(build.Category != appleAppAttestTestFlightCategory && build.Category != appleAppAttestAppStoreCategory) ||
			build.BundleVersion == "" || len(build.BundleVersion) > 64 ||
			strings.ContainsAny(build.BundleVersion, "\x00\r\n\t") || build.Artifact == [32]byte{} {
			return nil, ErrAppAttest
		}
		// Only Apple's signed fields identify the running artifact. The
		// request lane is checked separately and cannot disambiguate builds.
		identity := AppAttestRelease{Category: build.Category, BundleVersion: build.BundleVersion}
		if _, exists := approved[identity]; exists {
			return nil, ErrAppAttest
		}
		approved[identity] = build
	}

	return func(ctx context.Context, input store.AppleReminderVerification) (store.AppleReminderDevice, error) {
		var device store.AppleReminderDevice
		// The evidence starts with the 32-byte key ID, followed by Apple's
		// unmodified attestation or assertion object.
		if len(input.Evidence) <= sha256.Size || ctx.Err() != nil {
			return device, ErrAppAttest
		}
		keyID := [32]byte(input.Evidence[:sha256.Size])
		object := input.Evidence[sha256.Size:]
		scope := store.AppleReminderKeyScope{
			Actor: input.Actor, Family: input.Family, Lane: input.Lane, AppIDHash: core.appIDHash, Production: true,
		}
		switch input.Operation {
		case "enroll":
			registration, err := core.VerifyAttestation(object, input.ClientDataHash, keyID, now())
			if err != nil {
				return device, err
			}
			if err := settings.RegisterAppleReminderKey(ctx, scope, keyID, registration.PublicKeyDER, input.Enrollment); err != nil {
				return device, err
			}
			return store.AppleReminderDevice{Device: keyID}, nil
		case "prepare", "issue", "complete", "cancel-transfer", "status", "reserve", "register":
		default:
			return device, ErrAppAttest
		}

		key, err := settings.LoadAppleReminderKey(ctx, scope, keyID)
		if err != nil {
			return device, err
		}
		assertion, err := core.VerifyAssertion(object, appleReminderOptInHash(input.ClientDataHash), key.PublicKeyDER, key.Counter)
		if err != nil || assertion.Release == nil {
			return device, ErrAppAttest
		}
		build, ok := approved[*assertion.Release]
		if !ok || build.Lane != input.Lane {
			return device, ErrAppAttest
		}
		if err := settings.AdvanceAppleReminderCounter(ctx, scope, keyID, key.Counter, assertion.Counter); err != nil {
			return device, err
		}
		return store.AppleReminderDevice{Device: keyID, Build: build.Artifact, NotificationsAllowed: true}, nil
	}, nil
}

func appleReminderOptInHash(challenge [32]byte) [32]byte {
	// Approved clients sign this digest only after confirming current OS
	// notification permission. An assertion over the bare challenge fails.
	return sha256.Sum256(append([]byte("mychef-apns-opt-in-v1\x00"), challenge[:]...))
}
