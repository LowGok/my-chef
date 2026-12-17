package providers

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
)

func (t plannerTransport) submit(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	base, standard := t.base.(*http.Transport)
	_, bounded := ctx.Deadline()
	if !standard || base == nil || !bounded || ctx.Err() != nil ||
		req.URL.Scheme != "https" || req.Method != http.MethodPost || req.Body == nil {
		closePlannerRequest(req)
		return nil, errors.New("public planner requires a bounded HTTPS transport")
	}
	transport := base.Clone()
	if transport.Dial != nil || transport.DialTLS != nil || transport.DialTLSContext != nil || //nolint:staticcheck // Reject legacy dial hooks outside the tracked connection.
		len(transport.TLSNextProto) != 0 || transport.TLSClientConfig != nil && transport.TLSClientConfig.InsecureSkipVerify {
		closePlannerRequest(req)
		return nil, errors.New("public planner requires a bounded HTTPS transport")
	}
	local, cancel := context.WithCancel(ctx)
	release, err := t.begin(local, cancel, t.stage)
	if err != nil {
		cancel()
		closePlannerRequest(req)
		return nil, err
	}

	wire := &plannerWire{}
	transport.DisableKeepAlives = true
	dial := transport.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return wire.dial(ctx, dial, network, address)
	}
	finish := sync.OnceFunc(func() {
		cancel()
		wire.stop()
		release()
	})
	stopWatch := context.AfterFunc(local, finish)
	closeWire := func() {
		stopWatch()
		finish()
	}
	outbound := req.WithContext(local)
	outbound.GetBody = nil
	response, err := transport.RoundTrip(outbound)
	if err != nil {
		closeWire()
		return nil, err
	}
	response.Body = &plannerResponseBody{ReadCloser: response.Body, closeWire: closeWire}
	return response, nil
}

func closePlannerRequest(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}

type plannerResponseBody struct {
	io.ReadCloser
	closeWire func()
}

func (body *plannerResponseBody) Close() error {
	body.closeWire()
	return body.ReadCloser.Close()
}

// Each submission owns a new transport and its connections. Early response
// headers and httptrace callbacks cannot prove that the writer has finished.
type plannerWire struct {
	mu      sync.Mutex
	closed  bool
	started []*plannerConn
}

func (wire *plannerWire) dial(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), network, address string) (net.Conn, error) {
	conn, err := dial(ctx, network, address)
	if err != nil {
		return nil, err
	}
	wire.mu.Lock()
	defer wire.mu.Unlock()
	if wire.closed {
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	tracked := &plannerConn{Conn: conn}
	wire.started = append(wire.started, tracked)
	return tracked, nil
}

func (wire *plannerWire) stop() {
	wire.mu.Lock()
	wire.closed = true
	started := wire.started
	wire.mu.Unlock()
	for _, conn := range started {
		conn.stop()
	}
}

type plannerConn struct {
	net.Conn
	closing atomic.Bool
	writing sync.Mutex
}

func (conn *plannerConn) Write(data []byte) (int, error) {
	conn.writing.Lock()
	defer conn.writing.Unlock()
	if conn.closing.Load() {
		return 0, net.ErrClosed
	}
	return conn.Conn.Write(data)
}

func (conn *plannerConn) stop() {
	conn.closing.Store(true)
	_ = conn.Close()
	// Closing the socket interrupts any pending write. Wait for it to leave
	// before releasing the public policy and consent locks.
	conn.writing.Lock()
	conn.writing.Unlock() //nolint:staticcheck // This barrier waits for the interrupted write to exit.
}
