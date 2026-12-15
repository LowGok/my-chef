package billing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"
	"time"
)

func TestSandboxProviderFenceHoldsUntilTLSWrite(t *testing.T) {
	received, reply := make(chan struct{}), make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(received)
		<-reply
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second

	beforeFlush, flush, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx := WithProviderSubmission(t.Context(), func(context.Context) (func(), error) {
		return func() { close(released) }, nil
	})
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			close(beforeFlush)
			<-flush
		},
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer offline-test")
	result := make(chan error, 1)
	go func() {
		response, err := submitProviderRequest(client, request)
		if err == nil {
			err = response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				err = fmt.Errorf("unexpected response %d", response.StatusCode)
			}
		}
		result <- err
	}()
	select {
	case <-beforeFlush:
		select {
		case <-released:
			t.Error("identity fence released before the request was flushed")
		default:
		}
	case <-time.After(2 * time.Second):
		t.Error("request did not reach the pre-flush hook")
	}
	close(flush)
	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Error("server did not receive the exact request")
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Error("identity fence held while the provider waited to respond")
	}
	close(reply)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestSandboxProviderDialEndsAtAbsoluteDeadline(t *testing.T) {
	dialed, stopped, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
	base, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	ctx := WithProviderSubmission(base, func(context.Context) (func(), error) {
		return func() { close(released) }, nil
	})
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(dialed)
		select {
		case <-ctx.Done():
			close(stopped)
			return nil, ctx.Err()
		case <-time.After(1500 * time.Millisecond):
			return nil, errors.New("dial outlasted the app sandbox")
		}
	}}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://sandbox.example.test/purchase", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := submitProviderRequest(&http.Client{Transport: transport, Timeout: 2 * time.Second}, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want sandbox deadline", err)
	}
	for name, signal := range map[string]<-chan struct{}{"dial start": dialed, "dial cancellation": stopped, "fence release": released} {
		select {
		case <-signal:
		case <-time.After(time.Second):
			t.Errorf("missing %s", name)
		}
	}
}

func TestSandboxProviderFenceHoldsThroughPOSTBody(t *testing.T) {
	received, reply := make(chan string, 1), make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || err != nil {
			http.Error(w, "bad fixture request", http.StatusBadRequest)
			return
		}
		received <- string(body)
		<-reply
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second

	reading, writeBody, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx := WithProviderSubmission(t.Context(), func(context.Context) (func(), error) {
		return func() { close(released) }, nil
	})
	data := `{"ackIds":["offline-test"]}`
	body := &heldProviderBody{reading: reading, ready: writeBody, data: []byte(data)}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, body)
	if err != nil {
		t.Fatal(err)
	}
	request.ContentLength = int64(len(data))
	result := make(chan error, 1)
	go func() {
		response, err := submitProviderRequest(client, request)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				err = fmt.Errorf("unexpected response %d", response.StatusCode)
			}
		}
		result <- err
	}()
	select {
	case <-reading:
		select {
		case <-released:
			t.Error("submission fence released before the POST body was written")
		default:
		}
	case <-time.After(time.Second):
		t.Error("scoped worker POST did not reach its write")
	}
	close(writeBody)
	select {
	case got := <-received:
		if got != data {
			t.Error("server received different bytes")
		}
	case <-time.After(time.Second):
		t.Error("server did not receive the scoped worker POST")
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Error("submission fence held while the provider waited to respond")
	}
	close(reply)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

type heldProviderBody struct {
	reading chan<- struct{}
	ready   <-chan struct{}
	data    []byte
	started bool
}

func (b *heldProviderBody) Read(buf []byte) (int, error) {
	if !b.started {
		b.started = true
		close(b.reading)
		<-b.ready
	}
	if len(b.data) == 0 {
		return 0, io.EOF
	}
	n := copy(buf, b.data)
	b.data = b.data[n:]
	return n, nil
}
