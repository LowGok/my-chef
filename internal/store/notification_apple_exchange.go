package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
)

// AppleReminderVerifier must verify enrollment or a fresh assertion bound to
// ClientDataHash and the approved signing identity for the requested action. The digests it
// returns are verified server facts, never identifiers chosen by the caller.
// Verification runs under the ingress admission fence and must honor cancellation.
type AppleReminderVerifier func(context.Context, AppleReminderVerification) (AppleReminderDevice, error)

type AppleReminderVerification struct {
	Operation      string
	Lane           string
	Family         string
	Actor          PersonalActor
	RequestDigest  [sha256.Size]byte
	ClientDataHash [sha256.Size]byte
	Enrollment     AppleReminderEnrollmentClaim
	Evidence       []byte
}

type AppleReminderDevice struct {
	Device [sha256.Size]byte
	Build  [sha256.Size]byte
	// NotificationsAllowed comes from verified native opt-in evidence.
	NotificationsAllowed bool
}

type AppleReminderActionInput struct {
	Ticket               string `json:"ticket,omitempty"`
	Attempt              string `json:"attempt,omitempty"`
	Proof                string `json:"proof,omitempty"`
	CallbackDigest       string `json:"callbackDigest,omitempty"`
	Permit               string `json:"permit,omitempty"`
	EnrollmentKey        string `json:"enrollmentKey,omitempty"`
	RecoveryProof        string `json:"recoveryProof,omitempty"`
	SourceReference      string `json:"sourceReference,omitempty"`
	DestinationReference string `json:"destinationReference,omitempty"`
}

type AppleReminderExchangeInput struct {
	Bootstrap   string `json:"bootstrap"`
	Attestation string `json:"attestation"`
	Callback    string `json:"callback,omitempty"`
	AppleReminderActionInput
}

type AppleReminderExchangeResult struct {
	Ticket          string
	SourceReference string
	SameFamily      bool
	Challenge       *appleReminderChallenge
	Confirmed       bool
	Registration    *appleReminderRegistrationPermit
}

const appleReminderAttestationMax = 16 * 1024

func (s *ReminderSettings) ExchangeAppleReminder(ctx context.Context, verify AppleReminderVerifier, actor PersonalActor, family, lane, action string, input AppleReminderExchangeInput) (AppleReminderExchangeResult, error) {
	var result AppleReminderExchangeResult
	if verify == nil || !validPersonalID(input.Bootstrap) {
		return result, ErrReminderPermission
	}
	digest, proof, err := appleReminderRequestBinding(actor, family, lane, action, input.AppleReminderActionInput)
	if err != nil {
		return result, err
	}
	defer clear(proof)
	var callback [32]byte
	if appleReminderFreshAction(action) || input.RecoveryProof != "" {
		raw, err := hex.DecodeString(input.CallbackDigest)
		if err != nil || len(raw) != len(callback) {
			return result, ErrReminderInput
		}
		copy(callback[:], raw)
	}
	if action == "register" {
		actual, err := appleCallbackDigest([]byte(input.Callback))
		if err != nil || actual != callback {
			return result, ErrReminderInput
		}
	} else if input.Callback != "" {
		return result, ErrReminderInput
	}
	evidence, err := appleReminderDecode(input.Attestation, appleReminderAttestationMax)
	if err != nil {
		return result, err
	}
	defer clear(evidence)
	if action == "enroll" {
		key, err := hex.DecodeString(input.EnrollmentKey)
		if err != nil || len(evidence) <= sha256.Size || !bytes.Equal(key, evidence[:sha256.Size]) {
			return result, ErrReminderInput
		}
	}
	bootstrap, err := s.consumeAppleReminderBootstrap(ctx, actor, family, lane, action, input.Bootstrap, digest)
	if err != nil {
		return result, err
	}
	device, err := verify(ctx, AppleReminderVerification{
		Operation: action, Lane: lane, Family: family, Actor: actor, RequestDigest: digest, ClientDataHash: bootstrap.hash,
		Enrollment: bootstrap.enrollment, Evidence: evidence,
	})
	if err != nil || ctx.Err() != nil || device.Device == [32]byte{} {
		return result, ErrReminderPermission
	}
	if action == "enroll" {
		return result, nil
	}
	if !device.NotificationsAllowed {
		return result, ErrReminderPermission
	}
	authority := appleReminderAuthority{actor: actor, family: family, lane: lane, device: device.Device, build: device.Build, consent: bootstrap.consent}
	switch action {
	case "prepare":
		var preparation appleReminderPreparation
		preparation, err = s.prepareAppleReminderHandoff(ctx, authority)
		result.Ticket, result.SourceReference = preparation.Ticket, preparation.SourceReference
	case "issue":
		var challenge appleReminderChallenge
		challenge, err = s.issueAppleReminderHandoff(ctx, authority, input.AppleReminderActionInput)
		if err == nil {
			result.Challenge = &challenge
		}
	case "complete":
		err = s.completeAppleReminderHandoff(ctx, authority, input.Attempt, proof)
	case "cancel-transfer":
		result.SameFamily, err = s.cancelAppleReminderTransfer(ctx, authority, input.Attempt, input.SourceReference, input.DestinationReference)
	case "status":
		if input.RecoveryProof == "" {
			result.Confirmed, err = s.appleReminderHandoffConfirmed(ctx, authority, input.Attempt)
		} else {
			result.Confirmed, result.SourceReference, err = s.appleReminderHandoffCurrent(ctx, authority, input.Attempt, callback, input.RecoveryProof)
		}
	case "reserve":
		var permit appleReminderRegistrationPermit
		permit, err = s.reserveAppleReminderRegistration(ctx, authority, callback)
		if err == nil {
			result.Registration = &permit
		}
	case "register":
		err = s.registerReservedAppleReminder(ctx, authority, input.Permit, input.Callback)
	}
	return result, err
}

func appleReminderRequestBinding(actor PersonalActor, family, lane, action string, input AppleReminderActionInput) ([32]byte, []byte, error) {
	var digest [32]byte
	if !actor.Native || actor.UserID <= 0 || !canonicalAppleReminderHex(actor.SessionHash) ||
		!validPersonalID(family) || (lane != "app" && lane != PublicNativeLane) {
		return digest, nil, ErrReminderPermission
	}
	fresh := appleReminderFreshAction(action)
	recovering := action == "status" && input.RecoveryProof != ""
	if (!fresh && input.Permit != "") || (!fresh && !recovering && input.CallbackDigest != "") ||
		(!recovering && input.RecoveryProof != "") {
		return digest, nil, ErrReminderInput
	}
	if action != "enroll" && input.EnrollmentKey != "" {
		return digest, nil, ErrReminderInput
	}
	if action != "issue" && action != "cancel-transfer" && input.SourceReference != "" {
		return digest, nil, ErrReminderInput
	}
	if input.DestinationReference != "" {
		if action != "cancel-transfer" {
			return digest, nil, ErrReminderInput
		}
		sealed, err := appleReminderDecode(input.DestinationReference, 512)
		clear(sealed)
		if err != nil {
			return digest, nil, err
		}
	}
	var proof []byte
	switch action {
	case "reserve", "register":
		if !canonicalAppleReminderHex(input.CallbackDigest) || input.Ticket != "" || input.Attempt != "" || input.Proof != "" ||
			(action == "reserve" && input.Permit != "") || (action == "register" && !canonicalAppleReminderHex(input.Permit)) {
			return digest, nil, ErrReminderInput
		}
	case "prepare", "enroll":
		if input.Ticket != "" || input.Attempt != "" || input.Proof != "" {
			return digest, nil, ErrReminderInput
		}
		if action == "enroll" && !canonicalAppleReminderHex(input.EnrollmentKey) {
			return digest, nil, ErrReminderInput
		}
	case "issue", "cancel-transfer":
		cancel := action == "cancel-transfer"
		if input.Proof != "" || (cancel && (input.SourceReference == "" || !validPersonalID(input.Attempt))) {
			return digest, nil, ErrReminderInput
		}
		if input.SourceReference == "" {
			if !canonicalAppleReminderHex(input.Ticket) || input.Attempt != "" {
				return digest, nil, ErrReminderInput
			}
		} else {
			if input.Ticket != "" || (input.Attempt != "" && !validPersonalID(input.Attempt)) {
				return digest, nil, ErrReminderInput
			}
			sealed, err := appleReminderDecode(input.SourceReference, 512)
			clear(sealed)
			if err != nil {
				return digest, nil, err
			}
		}
	case "complete":
		if input.Ticket != "" || !validPersonalID(input.Attempt) {
			return digest, nil, ErrReminderInput
		}
		var err error
		proof, err = appleReminderDecode(input.Proof, sha256.Size)
		if err != nil || len(proof) != sha256.Size {
			clear(proof)
			return digest, nil, ErrReminderInput
		}
	case "status":
		if input.Ticket != "" || input.Proof != "" || !validPersonalID(input.Attempt) {
			return digest, nil, ErrReminderInput
		}
		if recovering && (!canonicalAppleReminderHex(input.CallbackDigest) || !canonicalAppleReminderHex(input.RecoveryProof)) {
			return digest, nil, ErrReminderInput
		}
	default:
		return digest, nil, ErrReminderPermission
	}
	parts := []string{
		"mychef-apns-exchange-v1", action, lane, family, strconv.FormatInt(actor.UserID, 10),
		actor.SessionHash, input.Ticket, input.Attempt, input.Proof,
	}
	if fresh {
		parts = append(parts, input.CallbackDigest, input.Permit)
	}
	if action == "enroll" {
		parts = append(parts, input.EnrollmentKey)
	}
	if recovering {
		parts = append(parts, input.CallbackDigest, input.RecoveryProof)
	}
	if input.SourceReference != "" {
		parts = append(parts, input.SourceReference)
	}
	if input.DestinationReference != "" {
		parts = append(parts, input.DestinationReference)
	}
	digest = sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return digest, proof, nil
}

func canonicalAppleReminderHex(value string) bool {
	if len(value) != 64 {
		return false
	}
	data, err := hex.DecodeString(value)
	defer clear(data)
	return err == nil && value == hex.EncodeToString(data)
}

func appleReminderDecode(value string, maximum int) ([]byte, error) {
	if value == "" || len(value) > base64.StdEncoding.EncodedLen(maximum) {
		return nil, ErrReminderInput
	}
	data, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || len(data) > maximum || base64.StdEncoding.EncodeToString(data) != value {
		clear(data)
		return nil, ErrReminderInput
	}
	return data, nil
}

func appleReminderFreshAction(action string) bool {
	return action == "reserve" || action == "register"
}
