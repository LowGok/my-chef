package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/store"
)

func continuityKeys(t *testing.T, value byte) string {
	t.Helper()
	encode := func(v byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{v}, 32)) }
	raw, err := json.Marshal(map[string]any{"active": "fixture", "keys": map[string]string{"fixture": encode(7)}, "rate_key": encode(value)})
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(t.TempDir(), "proofs.json")
	if err := os.WriteFile(name, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return name
}

// Start the ordinary executable with collection disabled. The migrated store
// still needs its original identity authority before it opens the journal.
func continuityStart(t *testing.T, path, keys string, admit bool) {
	t.Helper()
	continuityStartPair(t, path, path+".lifecycle", keys, admit)
}

func continuityStartPair(t *testing.T, path, journal, keys string, admit bool) {
	t.Helper()
	cmd, origin := lifecycleRuntimeCommand(t, path, journal)
	if keys != "" {
		cmd.Env = append(cmd.Env, "MYCHEF_EMAIL_PROOF_KEYS_FILE="+keys)
	}
	var log bytes.Buffer
	cmd.Stderr, cmd.Stdout = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			if err := <-done; err == nil {
				t.Error("child exited cleanly before the expected shutdown")
			}
		}
	}()
	client := http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	defer client.CloseIdleConnections()
	deadline := time.NewTimer(12 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			waited = true
			if admit || err == nil {
				t.Fatalf("unexpected startup exit: %v: %s", err, log.String())
			}
			return
		case <-deadline.C:
			t.Fatal("ordinary app failed to become ready or refuse startup")
		case <-tick.C:
			response, err := client.Get(origin + "/readyz")
			if err != nil {
				continue
			}
			_ = response.Body.Close()
			if !admit {
				t.Fatalf("inadmissible process started listening: HTTP %d", response.StatusCode)
			}
			if response.StatusCode != http.StatusOK {
				continue
			}
			for _, file := range []string{path, journal} {
				if unlock, err := store.LockApplication(file); err == nil {
					unlock()
					t.Fatal("ready application allowed a second writer", filepath.Base(file))
				}
			}
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				waited = true
				if err != nil {
					t.Fatalf("unclean shutdown: %v: %s", err, log.String())
				}
			case <-deadline.C:
				t.Fatal("application did not release its locks")
			}
			return
		}
	}
}

func TestAccountContinuityStartup(t *testing.T) {
	t.Run("unbound", func(t *testing.T) {
		s, j := runtimeDatabase(t)
		continuityStart(t, s.Path, "", true)
		continuityStart(t, s.Path, continuityKeys(t, 8), true)
		if bound, err := s.ConfigureNewsletterIdentityIfBound(t.Context(), nil); err != nil || bound {
			t.Fatal("startup changed a fresh namespace", err)
		}
		if err := j.CheckReady(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("migrated", func(t *testing.T) {
		path := newsletterServeFixture(t)
		prepareNewsletterMinimisationRole(t, path, true)
		key := os.Getenv("MYCHEF_EMAIL_PROOF_KEYS_FILE")
		t.Run("missing-key", func(t *testing.T) { continuityStart(t, path, "", false) })
		t.Run("changed-key", func(t *testing.T) { continuityStart(t, path, continuityKeys(t, 9), false) })
		for _, file := range []string{path, path + ".lifecycle"} {
			t.Run("locked-"+filepath.Base(file), func(t *testing.T) {
				unlock, err := store.LockApplication(file)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
				continuityStart(t, path, key, false)
			})
		}
		t.Run("restart", func(t *testing.T) {
			continuityStart(t, path, key, true)
			continuityStart(t, path, key, true)
		})
	})
}

// A closed handover can leave two valid copies with the same keys. Neither
// writer may admit customers with the other copy's lifecycle journal.
func TestAccountContinuityHandover(t *testing.T) {
	current := newsletterServeFixture(t)
	prepareNewsletterMinimisationRole(t, current, true)
	keys := os.Getenv("MYCHEF_EMAIL_PROOF_KEYS_FILE")
	other := newsletterServeFixture(t)
	prepareNewsletterMinimisationRole(t, other, false)

	continuityStart(t, current, keys, true)
	continuityStart(t, other, keys, true)
	continuityStartPair(t, current, other+".lifecycle", keys, false)
	continuityStartPair(t, other, current+".lifecycle", keys, false)
	continuityStart(t, current, keys, true)
	continuityStart(t, other, keys, true)
}
