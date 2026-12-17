package email

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/auth"
	"github.com/LowGok/my-chef/internal/email/mailqueue"
	"github.com/LowGok/my-chef/internal/store"
)

func TestWithdrawnPublicProofIsRetiredWhilePrivateProofCanSend(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "db"), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	keys, err := mailqueue.NewProofKeys("fixture", map[string][]byte{"fixture": bytes.Repeat([]byte{9}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	q := Queue{Store: db, ProofKeys: keys, Now: func() time.Time { return now }}
	signup := auth.SignUp{Store: db, Keys: keys, RateKey: bytes.Repeat([]byte{6}, 32),
		Origin: "https://private.example.test", Now: q.Now}
	if _, err := db.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, now); err != nil {
		t.Fatal(err)
	}
	issue := func(public bool, email string) {
		t.Helper()
		intake := ctx
		if public {
			intake = auth.WithPublicBrowserPolicy(ctx, 1)
		}
		request := auth.SignUpRequest{Email: email, SignUpDetails: auth.SignUpDetails{
			FirstName: "Proof", LastName: "Fixture", Username: "fixture",
		}}
		if wait, err := signup.Request(intake, "192.0.2.99", request); err != nil || wait != 0 {
			t.Fatalf("queue rejected proof intake: %d / %v", wait, err)
		}
		if worked, err := signup.Step(ctx); !worked || err != nil {
			t.Fatalf("queue did not issue proof: %v / %v", worked, err)
		}
	}
	issue(true, "public@example.test")
	issue(false, "private@example.test")
	if _, err := db.SetPublicNativeIdentityPolicy(ctx, 1, false, 0, now); err != nil {
		t.Fatal(err)
	}
	sender := &stubSender{binding: "fixture", result: deliveryResult{id: "accepted-fixture"}}
	worker := Worker{Queue: q, sender: sender, FingerprintKey: make([]byte, 32)}
	if worked, err := worker.Step(ctx); !worked || err != nil || sender.calls != 0 {
		t.Fatalf("withdrawn public proof reached the sender: count %d (worked %v, error %v)", sender.calls, worked, err)
	}
	if worked, err := worker.Step(ctx); !worked || err != nil || sender.calls != 1 {
		t.Fatalf("private proof did not independently send: count %d (worked %v, error %v)", sender.calls, worked, err)
	}
}
