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

func submitProviderRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	begin, _ := ctx.Value(providerSubmissionKey{}).(providerSubmission)
	if begin == nil {
		return client.Do(req)
	}
	release, err := begin(ctx)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	finished := func() { once.Do(release) }
	defer finished()

	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		// In-process transports are injected by tests. They have no wire
		// send to observe, so hold the fence for their whole invocation.
		return client.Do(req)
	}
	bodyless := req.Body == nil && req.ContentLength == 0 && (req.Method == http.MethodGet || appleSandboxFinishRequest(req))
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
		return &providerSubmissionConn{Conn: conn, remaining: req.ContentLength, finish: func() {
			submitted.Store(true)
			finished()
		}}, nil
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

func appleSandboxFinishRequest(req *http.Request) bool {
	if req.Method != http.MethodPost || req.URL.Scheme != "https" ||
		req.URL.Host != appleSandboxHost || req.URL.RawQuery != "" ||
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
	finish    func()
}

func (c *providerSubmissionConn) Write(data []byte) (int, error) {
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
