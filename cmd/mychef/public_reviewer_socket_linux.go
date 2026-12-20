package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LowGok/my-chef/internal/config"
	httpapi "github.com/LowGok/my-chef/internal/http"
	"golang.org/x/sys/unix"
)

var errReviewerActivation = errors.New("invalid reviewer socket activation")

type reviewerSocket struct {
	path string
	peer config.PublicReviewerPeer
}

func reviewerActivationNames(pid, count, names string, expectedPID, expectedCount int) ([]string, error) {
	if pid != strconv.Itoa(expectedPID) || count != strconv.Itoa(expectedCount) {
		return nil, errReviewerActivation
	}
	list := strings.Split(names, ":")
	if len(list) != expectedCount {
		return nil, errReviewerActivation
	}
	return list, nil
}

func activatedReviewerSockets(expected map[string]reviewerSocket) (map[string]net.Listener, error) {
	names, err := reviewerActivationNames(os.Getenv("LISTEN_PID"), os.Getenv("LISTEN_FDS"), os.Getenv("LISTEN_FDNAMES"), os.Getpid(), len(expected))
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if _, ok := expected[name]; !ok || seen[name] {
			return nil, errReviewerActivation
		}
		seen[name] = true
	}

	result := make(map[string]net.Listener, len(names))
	for index, name := range names {
		// systemd starts its named listening descriptors at three. Adopt the
		// descriptors only after validating their process, count and names.
		file := os.NewFile(uintptr(3+index), name)
		if file == nil {
			closeReviewerListeners(result)
			return nil, errReviewerActivation
		}
		defer func() { _ = file.Close() }()
		socket := expected[name]
		if !reviewerSocketNodeOwned(socket.path, 0, socket.peer.GID) {
			closeReviewerListeners(result)
			return nil, errReviewerActivation
		}
		listener, err := reviewerSocketFromFile(file, socket.path)
		if err != nil {
			closeReviewerListeners(result)
			return nil, err
		}
		result[name] = &reviewerPeerListener{
			UnixListener: listener, peer: socket.peer, slots: make(chan struct{}, 64),
		}
	}
	return result, nil
}

func closeReviewerListeners(listeners map[string]net.Listener) {
	for _, listener := range listeners {
		_ = listener.Close()
	}
}

func reviewerSocketNodeOwned(path string, uid, gid uint32) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || len(path) > 107 {
		return false
	}
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil || stat.Uid != uid || stat.Gid != gid ||
		stat.Mode&(unix.S_IFMT|07777) != unix.S_IFSOCK|0660 {
		return false
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if err := unix.Lstat(dir, &stat); err != nil || stat.Uid != uid ||
			stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&0022 != 0 {
			return false
		}
		if dir == "/" {
			return true
		}
	}
}

func reviewerSocketFromFile(file *os.File, expectedPath string) (*net.UnixListener, error) {
	fd := int(file.Fd())
	address, addrErr := unix.Getsockname(fd)
	unixAddress, unixOK := address.(*unix.SockaddrUnix)
	kind, kindErr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	accepting, acceptErr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN)
	if addrErr != nil || kindErr != nil || acceptErr != nil || !unixOK ||
		unixAddress.Name != expectedPath || !filepath.IsAbs(expectedPath) || kind != unix.SOCK_STREAM || accepting != 1 {
		return nil, errReviewerActivation
	}
	listener, err := net.FileListener(file)
	if err != nil {
		return nil, errReviewerActivation
	}
	converted, ok := listener.(*net.UnixListener)
	if !ok {
		_ = listener.Close()
		return nil, errReviewerActivation
	}
	converted.SetUnlinkOnClose(false)
	return converted, nil
}

func reviewerUnixPeer(connection *net.UnixConn, peer config.PublicReviewerPeer) bool {
	conn, err := connection.SyscallConn()
	if err != nil {
		return false
	}
	var matched bool
	err = conn.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		matched = err == nil && cred != nil && cred.Uid == peer.UID && cred.Gid == peer.GID
	})
	return err == nil && matched
}

type reviewerPeerListener struct {
	*net.UnixListener
	peer  config.PublicReviewerPeer
	slots chan struct{}
}

func (l *reviewerPeerListener) Accept() (net.Conn, error) {
	for {
		connection, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		if reviewerUnixPeer(connection, l.peer) {
			select {
			case l.slots <- struct{}{}:
				return &reviewerAcceptedConn{UnixConn: connection, slots: l.slots}, nil
			default:
			}
		}
		_ = connection.Close()
	}
}

type reviewerAcceptedConn struct {
	*net.UnixConn
	slots chan struct{}
	once  sync.Once
}

func (c *reviewerAcceptedConn) Close() error {
	err := c.UnixConn.Close()
	c.once.Do(func() { <-c.slots })
	return err
}

type reviewerDeadlineKey struct{}

func serveActivatedReviewer(ctx context.Context, listener net.Listener, handler http.Handler, stopped func(), logger *slog.Logger) *http.Server {
	server := &http.Server{
		DisableGeneralOptionsHandler: true,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			deadline := r.Context().Value(reviewerDeadlineKey{}).(time.Time)
			reqCtx, cancel := context.WithDeadline(r.Context(), deadline)
			defer cancel()
			if err := http.NewResponseController(w).SetWriteDeadline(deadline); err != nil {
				w.Header().Set("Cache-Control", "no-store")
				http.Error(w, "Reviewer temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			handler.ServeHTTP(w, r.WithContext(reqCtx))
		}),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return context.WithValue(ctx, reviewerDeadlineKey{}, time.Now().Add(30*time.Second))
		},
	}
	server.SetKeepAlivesEnabled(false)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("activated reviewer listener stopped")
			stopped()
		}
	}()
	return server
}

func startActivatedPublicReviewer(ctx context.Context, api *httpapi.API, cfg config.PublicReviewerIngress, logger *slog.Logger) (func(), error) {
	listeners, err := activatedReviewerSockets(map[string]reviewerSocket{
		"reviewer":         {path: cfg.Unix.Socket, peer: cfg.Unix.Relay},
		"reviewer-control": {path: cfg.ControlSocket, peer: cfg.Unix.Operator},
	})
	if err != nil {
		return nil, err
	}
	if uid := uint32(os.Geteuid()); uid == 0 || uid == cfg.Unix.Relay.UID || uid == cfg.Unix.Operator.UID {
		closeReviewerListeners(listeners)
		return nil, errReviewerActivation
	}
	handler, control, err := api.PublicReviewerLocalEntry(ctx, cfg.AccountID, cfg.AccountInstance)
	if err != nil {
		closeReviewerListeners(listeners)
		return nil, err
	}
	serveCtx, cancel := context.WithCancel(ctx)
	data := serveActivatedReviewer(serveCtx, listeners["reviewer"], handler, cancel, logger)
	operator := serveActivatedReviewer(serveCtx, listeners["reviewer-control"], publicReviewerLocalOperator(control), cancel, logger)
	context.AfterFunc(serveCtx, func() {
		_ = operator.Close()
		_ = data.Close()
	})
	return func() {
		cancel()
		_ = operator.Close()
		_ = data.Close()
	}, nil
}

func reviewerRelayTransport(path string, gid uint32) *http.Transport {
	return &http.Transport{
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 16 << 10,
		ResponseHeaderTimeout:  25 * time.Second,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if !reviewerSocketNodeOwned(path, 0, gid) {
				return nil, errReviewerActivation
			}
			dialer := net.Dialer{Timeout: 5 * time.Second}
			conn, err := dialer.DialContext(ctx, "unix", path)
			if err != nil {
				return nil, errReviewerActivation
			}
			unixConn, ok := conn.(*net.UnixConn)
			if !ok || !reviewerUnixPeer(unixConn, config.PublicReviewerPeer{}) {
				_ = conn.Close()
				return nil, errReviewerActivation
			}
			return conn, nil
		},
	}
}

func runPublicReviewerRelay(args []string) int {
	logger := slog.Default()
	flags := flag.NewFlagSet("reviewer-relay", flag.ContinueOnError)
	listenerPath := flags.String("socket", "", "Activated edge socket path")
	backendPath := flags.String("backend", "", "Backend socket path")
	peerUID := flags.Uint("connector-uid", 0, "Dedicated connector UID")
	peerGID := flags.Uint("connector-gid", 0, "Dedicated connector GID")
	backendGID := flags.Uint("backend-gid", 0, "Dedicated relay GID on backend socket")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return 2
	}
	const unset = 1<<32 - 1
	if *peerUID == 0 || *peerUID >= unset || *peerGID == 0 || *peerGID >= unset ||
		*backendGID == 0 || *backendGID >= unset || *backendGID == *peerGID ||
		*backendGID != uint(os.Getegid()) || *peerUID == uint(os.Geteuid()) || os.Geteuid() == 0 ||
		*listenerPath == *backendPath || !reviewerSocketNodeOwned(*backendPath, 0, uint32(*backendGID)) {
		logger.Error("invalid reviewer relay configuration")
		return 2
	}
	listeners, err := activatedReviewerSockets(map[string]reviewerSocket{
		"reviewer-edge": {path: *listenerPath, peer: config.PublicReviewerPeer{UID: uint32(*peerUID), GID: uint32(*peerGID)}},
	})
	if err != nil {
		logger.Error("invalid reviewer relay activation")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, unix.SIGTERM)
	defer stop()
	server := serveActivatedReviewer(ctx, listeners["reviewer-edge"], httpapi.PublicReviewerRelay(reviewerRelayTransport(*backendPath, uint32(*backendGID))), stop, logger)
	<-ctx.Done()
	_ = server.Close()
	return 0
}
