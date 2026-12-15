package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/LowGok/my-chef/internal/store"
)

const appleReminderExchangePrefix = "planning-reminders/apple/"

func isAppleReminderExchange(suffix string) bool {
	operation, ok := strings.CutPrefix(suffix, appleReminderExchangePrefix)
	if !ok {
		return false
	}
	switch operation {
	case "prepare", "issue", "complete", "cancel-transfer", "status", "bootstrap", "enroll", "recover-enroll", "reserve", "register":
		return true
	default:
		return false
	}
}

func (a *API) registerAppleReminderExchange(mux *http.ServeMux) {
	if a.Config.AppleReminderVerifier == nil {
		return
	}
	for _, operation := range []string{"prepare", "issue", "complete", "cancel-transfer", "status", "bootstrap", "enroll", "recover-enroll", "reserve", "register"} {
		verified := a.guardVerified(func(w http.ResponseWriter, r *http.Request) {
			current := info(r)
			if current.Platform != "ios" {
				http.NotFound(w, r)
				return
			}
			actor := personalActor(r)
			if !a.throttle(w, r, "apple-reminder:"+strconv.FormatInt(actor.UserID, 10), 30) {
				return
			}
			if operation == "recover-enroll" {
				var input store.AppleReminderEnrollmentRecovery
				if !a.decodePersonal(w, r, &input, 2048) {
					return
				}
				enrolled, err := a.Config.Reminders.RecoverAppleReminderEnrollment(r.Context(), actor, current.Family, current.NativeLane, input)
				if err != nil {
					a.reminderError(w, r, err)
					return
				}
				a.write(w, http.StatusOK, map[string]bool{"enrolled": enrolled})
				return
			}
			if operation == "bootstrap" {
				var input store.AppleReminderBootstrapInput
				if !a.decodePersonal(w, r, &input, 2048) {
					return
				}
				challenge, err := a.Config.Reminders.IssueAppleReminderBootstrap(r.Context(),
					actor, current.Family, current.NativeLane, input)
				if err != nil {
					a.reminderError(w, r, err)
					return
				}
				a.write(w, http.StatusCreated, challenge)
				return
			}
			var input store.AppleReminderExchangeInput
			if !a.decodePersonal(w, r, &input, 24*1024) {
				return
			}
			result, err := a.Config.Reminders.ExchangeAppleReminder(r.Context(), a.Config.AppleReminderVerifier,
				actor, current.Family, current.NativeLane, operation, input)
			if err != nil {
				a.reminderError(w, r, err)
				return
			}
			switch operation {
			case "prepare":
				a.write(w, http.StatusCreated, map[string]string{"ticket": result.Ticket, "sourceReference": result.SourceReference})
			case "issue":
				a.write(w, http.StatusOK, result.Challenge)
			case "reserve":
				a.write(w, http.StatusCreated, result.Registration)
			case "complete", "enroll", "register":
				w.WriteHeader(http.StatusNoContent)
			case "cancel-transfer":
				a.write(w, http.StatusOK, map[string]bool{"sameFamily": result.SameFamily})
			case "status":
				a.write(w, http.StatusOK, struct {
					Confirmed       bool   `json:"confirmed"`
					SourceReference string `json:"sourceReference,omitempty"`
				}{result.Confirmed, result.SourceReference})
			}
		})
		mux.HandleFunc("POST /api/v1/"+appleReminderExchangePrefix+operation, func(w http.ResponseWriter, r *http.Request) {
			current := info(r)
			if !current.Native || (current.NativeLane != "app" && current.NativeLane != store.PublicNativeLane) || r.URL.RawQuery != "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			verified(w, r)
		})
	}
}
