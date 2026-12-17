package billing

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

type providerSubmissionKey struct{}
type providerAdmissionAtWriteKey struct{}
type providerSubmission func(context.Context) (func(), error)

// WithProviderSubmission adds the app server's admission check for one
// sandbox request. Provider methods check it again for each HTTP submission.
func WithProviderSubmission(ctx context.Context, begin func(context.Context) (func(), error)) context.Context {
	return context.WithValue(ctx, providerSubmissionKey{}, providerSubmission(begin))
}

func admitProviderProof(ctx context.Context) error {
	begin, _ := ctx.Value(providerSubmissionKey{}).(providerSubmission)
	if begin == nil {
		return nil
	}
	release, err := begin(ctx)
	if err != nil {
		return err
	}
	release()
	return nil
}

func requestProviderProof(ctx context.Context, receipt string, verify func(context.Context, string) (ProviderProof, error)) (ProviderProof, error) {
	if err := admitProviderProof(ctx); err != nil {
		return ProviderProof{}, err
	}
	return verify(ctx, receipt)
}

type providerSubmissionLease struct {
	mu       sync.Mutex
	release  func()
	finished bool
}

func (l *providerSubmissionLease) admit(ctx context.Context, begin providerSubmission) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	release, err := begin(ctx)
	if err != nil {
		return err
	}
	if release == nil {
		return ErrStoreUnavailable
	}
	l.mu.Lock()
	if l.finished || ctx.Err() != nil {
		l.mu.Unlock()
		release()
		return ErrStoreUnavailable
	}
	l.release = release
	l.mu.Unlock()
	return nil
}

func (l *providerSubmissionLease) finish() {
	l.mu.Lock()
	l.finished = true
	release := l.release
	l.release = nil
	l.mu.Unlock()
	if release != nil {
		release()
	}
}

func submitProviderRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	begin, _ := ctx.Value(providerSubmissionKey{}).(providerSubmission)
	if isPublicAppleFinish(ctx) && (begin == nil || !appleFinishRequest(req)) {
		return nil, ErrPurchaseBinding
	}
	if begin == nil {
		return client.Do(req)
	}
	lease := new(providerSubmissionLease)
	defer lease.finish()

	transport, realTransport := client.Transport.(*http.Transport)
	late, _ := ctx.Value(providerAdmissionAtWriteKey{}).(bool)
	if !late || !realTransport {
		if err := lease.admit(ctx, begin); err != nil {
			return nil, err
		}
	}
	if !realTransport {
		// Fixture transports have no wire write. Fence their whole invocation.
		return client.Do(req)
	}
	bodyless := req.Body == nil && req.ContentLength == 0 && (req.Method == http.MethodGet || appleFinishRequest(req))
	fixedBody := req.Method == http.MethodPost && req.Body != nil && req.ContentLength > 0
	if (!bodyless && !fixedBody) || len(req.TransferEncoding) != 0 || len(req.Trailer) != 0 ||
		req.Header.Get("Expect") != "" || req.Header.Get("Transfer-Encoding") != "" ||
		req.URL.Scheme != "https" || transport.DialTLS != nil || transport.DialTLSContext != nil { //nolint:staticcheck // Reject legacy TLS hooks that bypass the guarded dialer.
		return nil, ErrStoreUnavailable
	}
	if transport.Proxy != nil {
		proxy, err := transport.Proxy(req)
		if proxy != nil || err != nil {
			return nil, ErrStoreUnavailable
		}
	}
	// A fresh HTTP/1 connection has no reuse or HTTP/2 stream retry.
	one := transport.Clone()
	defer one.CloseIdleConnections()
	one.DisableKeepAlives = true
	one.Protocols = new(http.Protocols)
	one.Protocols.SetHTTP1(true)
	one.Proxy = nil
	tlsConfig := &tls.Config{}
	if one.TLSClientConfig != nil {
		tlsConfig = one.TLSClientConfig.Clone()
	}
	if tlsConfig.InsecureSkipVerify {
		return nil, ErrStoreUnavailable
	}
	tlsConfig.ServerName = req.URL.Hostname()
	tlsConfig.NextProtos = []string{"http/1.1"}
	dial := one.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	if client.Timeout <= 0 {
		return nil, ErrStoreUnavailable
	}
	dialCtx, stopDial := context.WithTimeout(ctx, client.Timeout)
	defer stopDial()
	deadline, _ := dialCtx.Deadline()
	var mu sync.Mutex
	var wire *tls.Conn
	var submitted atomic.Bool
	one.DialTLSContext = func(_ context.Context, network, addr string) (net.Conn, error) {
		raw, err := dial(dialCtx, network, addr)
		if err != nil {
			return nil, err
		}
		conn := tls.Client(raw, tlsConfig)
		if err := conn.HandshakeContext(dialCtx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		if err := dialCtx.Err(); err != nil {
			_ = raw.Close()
			return nil, err
		}
		if err := conn.SetWriteDeadline(deadline); err != nil {
			_ = raw.Close()
			return nil, err
		}
		wire = conn
		guarded := &providerSubmissionConn{Conn: conn, remaining: req.ContentLength, finish: func() {
			submitted.Store(true)
			lease.finish()
		}}
		if late {
			guarded.admit = func() error { return lease.admit(dialCtx, begin) }
		}
		return guarded, nil
	}
	scoped := *client
	scoped.Transport = one
	response, err := scoped.Do(req)
	if !submitted.Load() {
		// Stop the dial and close any connected socket before releasing a
		// failed or incomplete submission. Do can return before its writer.
		stopDial()
		mu.Lock()
		if wire != nil {
			_ = wire.NetConn().Close()
		}
		mu.Unlock()
		if response != nil {
			_ = response.Body.Close()
		}
		if err == nil {
			err = ErrStoreUnavailable
		}
		return nil, err
	}
	return response, err
}

type publicAppleFinishKey struct{}

func withPublicAppleFinish(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicAppleFinishKey{}, true)
}

func isPublicAppleFinish(ctx context.Context) bool {
	marked, _ := ctx.Value(publicAppleFinishKey{}).(bool)
	return marked
}

func appleFinishRequest(req *http.Request) bool {
	host := appleSandboxHost
	if isPublicAppleFinish(req.Context()) {
		host = appleProductionHost
	}
	if req.Method != http.MethodPost || req.URL.Scheme != "https" ||
		req.URL.Host != host || (req.Host != "" && req.Host != host) ||
		req.Body != nil || req.ContentLength != 0 || len(req.TransferEncoding) != 0 || len(req.Trailer) != 0 ||
		req.URL.RawQuery != "" ||
		req.URL.RawPath != "" || req.URL.ForceQuery || req.URL.User != nil || req.URL.Fragment != "" {
		return false
	}
	suffix, ok := strings.CutPrefix(req.URL.Path, "/inApps/v1/transactions/")
	id, hasSuffix := strings.CutSuffix(suffix, "/finish")
	return ok && hasSuffix && appleTransactionID.MatchString(id)
}

type providerSubmissionConn struct {
	net.Conn
	matched   int
	remaining int64
	admit     func() error
	finish    func()
}

func (c *providerSubmissionConn) Write(data []byte) (int, error) {
	if c.admit != nil && len(data) != 0 {
		if err := c.admit(); err != nil {
			return 0, err
		}
		c.admit = nil
	}
	n, err := c.Conn.Write(data)
	const endOfHeaders = "\r\n\r\n"
	for _, b := range data[:n] {
		if c.finish == nil {
			break
		}
		if c.matched == len(endOfHeaders) {
			c.remaining--
		} else if b == endOfHeaders[c.matched] {
			c.matched++
		} else if b == endOfHeaders[0] {
			c.matched = 1
		} else {
			c.matched = 0
		}
		if c.matched == len(endOfHeaders) && c.remaining == 0 {
			c.finish()
			c.finish = nil
		}
	}
	return n, err
}
