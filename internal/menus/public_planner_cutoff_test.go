package menus

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/providers"
	"github.com/LowGok/my-chef/internal/store"
)

func TestPublicPlannerCutoffStopsStalledProviderBeforeAcknowledging(t *testing.T) {
	db, owner := workerStore(t)
	ctx := t.Context()
	policy, err := db.SetPublicNativeIdentityPolicy(ctx, 0, true, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	key := store.PlannerPermissionKey{Owner: owner, Lane: store.PublicNativeLane,
		Handle: strings.Repeat("a", 32), PublicRevision: policy.Revision}
	if err := db.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=?", owner).Scan(&key.Incarnation); err != nil {
		t.Fatal(err)
	}
	providerReceived := make(chan struct{})
	connectionClosed := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
		close(providerReceived)
		<-r.Context().Done()
		close(connectionClosed)
	}))
	defer server.Close()
	provider, err := providers.NewRemote(
		providers.Credentials{APIKey: "synthetic-only", RecipeModel: "recipes", ImageModel: "images"},
		providers.RemoteOptions{RequirePlannerDispatch: true, Endpoint: server.URL, Client: server.Client()},
	)
	if err != nil {
		t.Fatal(err)
	}
	service, err := New(db, provider, nil, Options{RequirePlannerPermission: true})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	input := request("Belgium")
	actor := store.PersonalActor{UserID: owner}
	notice, err := service.PreparePlanner(ctx, key, actor, input, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.AllowPlanner(ctx, key, actor, input, false, notice.NoticeRevision); err != nil {
		t.Fatal(err)
	}
	select {
	case <-providerReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("provider transport did not deliver the synthetic body")
	}
	if db.PublicNativeIdentityWork.TryLock() {
		db.PublicNativeIdentityWork.Unlock()
		t.Error("public pause could acknowledge before provider connection teardown")
	}

	paused := make(chan error, 1)
	pauseContext, cancelPause := context.WithTimeout(ctx, 2*time.Second)
	defer cancelPause()
	go func() {
		_, err := db.SetPublicNativeIdentityPolicy(pauseContext, policy.Revision, false, 0, time.Now())
		paused <- err
	}()
	select {
	case err := <-paused:
		if err != nil {
			t.Fatal(err)
		}
	case <-pauseContext.Done():
		t.Fatal("public pause missed its deadline while the provider withheld its response")
	}
	select {
	case <-connectionClosed:
	case <-time.After(time.Second):
		t.Fatal("provider did not observe the closed request after withdrawal")
	}
	current, err := db.PublicNativeIdentityPolicy(ctx)
	if err != nil || current.Active || current.Revision != policy.Revision+1 {
		t.Fatalf("public pause was not persisted: %+v %v", current, err)
	}
	if _, err := service.PreparePlanner(ctx, key, actor, input, false); err == nil {
		t.Fatal("withdrawn authority could prepare another plan")
	}
}
