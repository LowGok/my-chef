package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/config"
	httpapi "github.com/LowGok/my-chef/internal/http"
)

func TestPublicReviewerActivationRejectsUnboundDescriptors(t *testing.T) {
	names, err := reviewerActivationNames("7", "2", "reviewer-control:reviewer", 7, 2)
	if err != nil || !reflect.DeepEqual(names, []string{"reviewer-control", "reviewer"}) {
		t.Fatal("exact process/count/name framing refused")
	}
	for _, values := range [][3]string{{"6", "2", "reviewer:reviewer-control"}, {"7", "3", "reviewer:reviewer-control:unexpected"}, {"7", "2", "reviewer"}} {
		if _, err := reviewerActivationNames(values[0], values[1], values[2], 7, 2); err == nil {
			t.Fatal("unsafe activation framing accepted")
		}
	}
	for _, order := range []string{"reviewer:reviewer", "reviewer:other"} {
		t.Setenv("LISTEN_PID", strconv.Itoa(os.Getpid()))
		t.Setenv("LISTEN_FDS", "2")
		t.Setenv("LISTEN_FDNAMES", order)
		if _, err := activatedReviewerSockets(map[string]reviewerSocket{"reviewer": {}, "reviewer-control": {}}); err == nil {
			t.Fatal("wrong activation name accepted")
		}
	}
}

func reviewerUnixFixture(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	directory, err := os.MkdirTemp("", "reviewer-socket.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	path := filepath.Join(directory, "fixture.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener, path
}

func TestPublicReviewerActivatedSocketTypePathAndCustody(t *testing.T) {
	listener, path := reviewerUnixFixture(t)
	f, err := listener.File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	adopted, err := reviewerSocketFromFile(f, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := adopted.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatal("closing an inherited listener removed its socket node")
	}
	if _, err := reviewerSocketFromFile(f, path+".wrong"); err == nil {
		t.Fatal("swapped path accepted")
	}
	if _, err := reviewerSocketFromFile(f, "@unsafe"); err == nil {
		t.Fatal("abstract path accepted")
	}
	ordinary, err := os.Create(filepath.Join(filepath.Dir(path), "regular"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ordinary.Close() }()
	if _, err := reviewerSocketFromFile(ordinary, path); err == nil {
		t.Fatal("ordinary descriptor accepted")
	}
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
	if reviewerSocketNodeOwned(path, uint32(os.Getuid()), uint32(os.Getgid())) {
		t.Fatal("world-writable path accepted")
	}
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	if reviewerSocketNodeOwned(path, uint32(os.Getuid()), uint32(os.Getgid()+1)) {
		t.Fatal("incorrect socket-group accepted")
	}
	if os.Getuid() != 0 && reviewerSocketNodeOwned(path, 0, uint32(os.Getgid())) {
		t.Fatal("unprivileged socket node accepted as root-owned")
	}
	link := filepath.Join(filepath.Dir(path), "link.sock")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if reviewerSocketNodeOwned(link, uint32(os.Getuid()), uint32(os.Getgid())) {
		t.Fatal("symlink accepted")
	}
}

func TestPublicReviewerKernelPeerAdmission(t *testing.T) {
	actual := config.PublicReviewerPeer{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	for _, fixture := range []struct {
		peer config.PublicReviewerPeer
		pass bool
	}{
		{actual, true},
		{config.PublicReviewerPeer{UID: actual.UID + 1, GID: actual.GID}, false},
		{config.PublicReviewerPeer{UID: actual.UID, GID: actual.GID + 1}, false},
	} {
		t.Run(fmt.Sprint(fixture.peer), func(t *testing.T) {
			raw, path := reviewerUnixFixture(t)
			if err := raw.SetDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			listener := &reviewerPeerListener{UnixListener: raw, peer: fixture.peer, slots: make(chan struct{}, 1)}
			caller, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = caller.Close() }()
			connection, err := listener.Accept()
			if fixture.pass {
				if err != nil {
					t.Fatal(err)
				}
				_ = connection.Close()
				_ = connection.Close()
				if len(listener.slots) != 0 {
					t.Fatal("accepted slot was not released")
				}
			} else if err == nil {
				_ = connection.Close()
				t.Fatal("wrong peer reached HTTP admission")
			}
		})
	}
}

func TestPublicReviewerTwoHopUnixSmokeAndRollback(t *testing.T) {
	peer := config.PublicReviewerPeer{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	listener := func() (*reviewerPeerListener, string) {
		raw, path := reviewerUnixFixture(t)
		return &reviewerPeerListener{UnixListener: raw, peer: peer, slots: make(chan struct{}, 2)}, path
	}
	dial := func(path string) *http.Transport {
		return &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			conn, err := d.DialContext(ctx, "unix", path)
			if err != nil {
				return nil, err
			}
			if !reviewerUnixPeer(conn.(*net.UnixConn), peer) {
				_ = conn.Close()
				return nil, errReviewerActivation
			}
			return conn, nil
		}}
	}
	backendListener, backendPath := listener()
	backend := serveActivatedReviewer(t.Context(), backendListener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-MyChef-Client-Ip") != "192.0.2.21" || r.Header.Get("Cf-Connecting-Ip") != "" {
			t.Error("relay did not reconstruct trusted rate-limit metadata")
		}
		_, _ = w.Write([]byte("disposable reviewer fixture"))
	}), func() {}, slog.Default())
	t.Cleanup(func() { _ = backend.Close() })
	edge, edgePath := listener()
	relay := serveActivatedReviewer(t.Context(), edge, httpapi.PublicReviewerRelay(dial(backendPath)), func() {}, slog.Default())
	t.Cleanup(func() { _ = relay.Close() })
	client := &http.Client{Transport: dial(edgePath), Timeout: 3 * time.Second}
	call := func(url string, want int) string {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Cf-Connecting-Ip", "192.0.2.21")
		request.Header.Set("X-MyChef-Client-Ip", "198.51.100.99")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != want || response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("got %d, want %d with no-store", response.StatusCode, want)
		}
		return string(body)
	}
	const statusURL = "http://mychef.dev/api/native/app/v1/identity-status"
	if got := call(statusURL, http.StatusOK); got != "disposable reviewer fixture" {
		t.Fatal("two-hop relay did not reach the tagged fixture")
	}
	call("http://mychef.dev/api/v1/newsletter/signup", http.StatusNotFound)
	if err := backend.Close(); err != nil {
		t.Fatal(err)
	}
	if got := call(statusURL, http.StatusServiceUnavailable); strings.Contains(got, "disposable reviewer fixture") {
		t.Fatal("rollback served stale reviewer output")
	}
}

func TestPublicReviewerUnixRejectsGeneralOptions(t *testing.T) {
	raw, path := reviewerUnixFixture(t)
	peer := config.PublicReviewerPeer{UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	listener := &reviewerPeerListener{UnixListener: raw, peer: peer, slots: make(chan struct{}, 1)}
	server := serveActivatedReviewer(t.Context(), listener, httpapi.PublicReviewerRelay(nil), func() {}, slog.Default())
	t.Cleanup(func() { _ = server.Close() })
	connection, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	if err := connection.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(connection, "OPTIONS * HTTP/1.1\r\nHost: mychef.dev\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusNotFound || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("general OPTIONS bypassed the reviewer handler: status %d", response.StatusCode)
	}
}
