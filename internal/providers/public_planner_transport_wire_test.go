package providers

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type syntheticPlannerBody struct {
	context.Context
	*strings.Reader
	ready   chan struct{}
	release chan struct{}
	first   sync.Once
}

func (b *syntheticPlannerBody) Read(contents []byte) (int, error) {
	b.first.Do(func() { close(b.ready) })
	select {
	case <-b.release:
		return b.Reader.Read(contents)
	case <-b.Context.Done():
		return 0, b.Context.Err()
	}
}

func TestPublicPlannerSubmissionClosesActualTLSTransportBeforeRelease(t *testing.T) {
	for _, major := range []int{1, 2} {
		t.Run(strconv.Itoa(major), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			const payload = "synthetic plan request"
			seen := make(chan int, 1)
			endResponse := make(chan struct{})
			s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bytes, err := io.ReadAll(io.LimitReader(r.Body, 4096))
				if err != nil || string(bytes) != payload {
					http.Error(w, "Unexpected fixture request", http.StatusBadRequest)
					return
				}
				seen <- r.ProtoMajor
				select {
				case <-endResponse:
					w.WriteHeader(http.StatusNoContent)
				case <-ctx.Done():
				}
			}))
			s.EnableHTTP2 = major == 2
			s.StartTLS()
			defer s.Close()
			defer cancel()

			body := &syntheticPlannerBody{Context: ctx, Reader: strings.NewReader(payload),
				ready: make(chan struct{}), release: make(chan struct{})}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, io.NopCloser(body))
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = int64(len(payload))
			finish := make(chan struct{})
			transport := &http.Transport{
				TLSClientConfig:   s.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
				ForceAttemptHTTP2: major == 2,
			}
			client := plannerTransport{
				base: transport, stage: PlannerTextDispatch,
				begin: func(context.Context, context.CancelFunc, PlannerDispatchStage) (func(), error) {
					return func() { close(finish) }, nil
				},
			}
			type result struct {
				status int
				err    error
			}
			done := make(chan result, 1)
			go func() {
				resp, err := client.RoundTrip(req)
				if err != nil {
					done <- result{err: err}
					return
				}
				_ = resp.Body.Close()
				done <- result{status: resp.StatusCode}
			}()
			select {
			case <-body.ready:
			case <-ctx.Done():
				t.Fatal("TLS transport did not start reading the synthetic body")
			}
			select {
			case <-finish:
				t.Fatal("pause was acknowledged before the synthetic body was written")
			default:
			}

			close(body.release)
			select {
			case protocol := <-seen:
				if protocol != major {
					t.Errorf("negotiated HTTP/%d, expected HTTP/%d", protocol, major)
				}
			case <-ctx.Done():
				t.Fatal("TLS handler did not read the full synthetic body")
			}
			select {
			case <-finish:
				t.Fatal("the lease was released while the connection was still in use")
			default:
			}
			close(endResponse)
			select {
			case outcome := <-done:
				if outcome.err != nil || outcome.status != http.StatusNoContent {
					t.Fatalf("provider response status=%d err=%v", outcome.status, outcome.err)
				}
			case <-ctx.Done():
				t.Fatal("TLS transport did not finish")
			}
			select {
			case <-finish:
			default:
				t.Fatal("closing the response did not release the lease")
			}
		})
	}
}

type plannerBlockedConn struct {
	net.Conn
	writing chan struct{}
}

func (conn *plannerBlockedConn) Write(data []byte) (int, error) {
	close(conn.writing)
	return conn.Conn.Write(data)
}

func TestPlannerWireStopPreemptsBlockedWrite(t *testing.T) {
	raw, receiver := net.Pipe()
	defer func() { _ = receiver.Close() }()
	observed := &plannerBlockedConn{Conn: raw, writing: make(chan struct{})}
	wire := &plannerWire{}
	conn, err := wire.dial(t.Context(), func(context.Context, string, string) (net.Conn, error) {
		return observed, nil
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := conn.Write([]byte("buffered fixture data"))
		result <- err
	}()
	select {
	case <-observed.writing:
	case <-time.After(5 * time.Second):
		t.Fatal("the synthetic write was never attempted")
	}
	wire.stop()
	if err := <-result; !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("the buffered fixture escaped teardown: %v", err)
	}
	if n, err := conn.Write([]byte("late fixture data")); n != 0 || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("the stopped wire admitted a new write: %d %v", n, err)
	}
}
