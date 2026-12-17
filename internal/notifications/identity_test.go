package notifications

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPushIdentityRestrictsPackageAndRejectsRouteMismatchBeforeWire(t *testing.T) {
	for _, lane := range []string{"preview", "app"} {
		packageID := "com.gkldevelopment.mychef.preview"
		if lane == "app" {
			packageID = "dev.mychef.app"
		}
		wire := 0
		now := time.Now()
		sender := &PushSender{identityLane: lane, environment: "production", androidPackage: packageID, topic: packageID, project: "mychef-fixture", now: func() time.Time { return now }, credential: func(context.Context, string) (string, error) { return "fixture", nil }, client: &http.Client{Transport: pushRoundTrip(func(r *http.Request) (*http.Response, error) {
			wire++
			if strings.Contains(r.URL.Path, "/messages:send") {
				var body struct {
					Message struct {
						Android struct {
							Package string `json:"restricted_package_name"`
						}
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Message.Android.Package != packageID {
					t.Fatal("FCM package not restricted", err)
				}
			} else if r.Header.Get("apns-topic") != packageID {
				t.Fatal("wrong APNs topic")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"name":"projects/mychef-fixture/messages/test"}`))}, nil
		})}}
		for _, provider := range []string{"apns", "fcm"} {
			d := Delivery{IdentityLane: lane, Environment: "production", Provider: provider, Token: strings.Repeat("a", 64), Reference: strings.Repeat("b", 32), Deadline: now.Add(time.Minute)}
			ctx := WithSubmissionGate(t.Context(), func() (func(), bool) { return func() {}, true })
			if sender.Send(ctx, d).State != Accepted {
				t.Fatal("matching delivery denied")
			}
			before := wire
			d.IdentityLane = "foreign"
			if sender.Send(t.Context(), d).State != Permanent {
				t.Fatal("wrong lane not rejected")
			}
			d.IdentityLane = lane
			d.Environment = "development"
			if sender.Send(t.Context(), d).State != Permanent || wire != before {
				t.Fatal("mismatched delivery reached provider")
			}
		}
	}
}

func TestPushIdentityConfigurationRequiresItsExactApp(t *testing.T) {
	for _, lane := range []string{"preview", "app", "unknown"} {
		if _, err := NewIdentityPushSender(lane, &ApplePush{Topic: "foreign.app"}, nil); err == nil {
			t.Fatal("wrong APNs topic accepted")
		}
		if _, err := NewIdentityPushSender(lane, nil, &GooglePush{Package: "foreign.app"}); err == nil {
			t.Fatal("wrong FCM package accepted")
		}
	}
	if _, err := NewIdentityPushSender("app", nil, &GooglePush{}); err == nil {
		t.Fatal("candidate implicitly reused Preview's package")
	}
}

func TestPublicNativePushSenderRequiresItsOwnLaneAndCurrentSubmissionPermit(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	material, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ApplePush{Team: "FIXTURE123", KeyID: "FIXTURE456", Topic: "dev.mychef.app",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: material})), Environment: "production"}
	public, err := NewIdentityPushSender("public-app", config, nil)
	if err != nil {
		t.Fatal("public sender rejected its production identity", err)
	}
	dev := *config
	dev.Environment = "development"
	if _, err := NewIdentityPushSender("public-app", &dev, nil); err == nil {
		t.Fatal("public sender accepted sandbox APNs")
	}
	pilot, err := NewIdentityPushSender("app", config, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	wire := 0
	provider := &http.Client{Transport: pushRoundTrip(func(r *http.Request) (*http.Response, error) {
		wire++
		if r.URL.Hostname() != "api.push.apple.com" || r.Header.Get("apns-topic") != config.Topic {
			t.Fatal("wrong production APNs wire destination")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	public.client, pilot.client = provider, provider
	delivery := Delivery{IdentityLane: "public-app", Environment: "production", Provider: "apns",
		Token: strings.Repeat("a", 64), Reference: strings.Repeat("b", 32), Deadline: at.Add(time.Minute)}
	allowed := WithSubmissionGate(t.Context(), func() (func(), bool) { return func() {}, true })
	stopped := WithSubmissionGate(t.Context(), func() (func(), bool) { return func() {}, false })
	if pilot.Send(allowed, delivery).State != Permanent ||
		public.Send(t.Context(), delivery).State != Permanent ||
		public.Send(stopped, delivery).State != Permanent || wire != 0 {
		t.Fatal("wrong-lane, ungated, or withdrawn delivery reached APNs")
	}
	if public.Send(allowed, delivery).State != Accepted || wire != 1 {
		t.Fatal("exact allowed public delivery did not reach APNs once")
	}
}
