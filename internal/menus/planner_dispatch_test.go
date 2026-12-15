package menus

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/LowGok/my-chef/internal/domain"
	"github.com/LowGok/my-chef/internal/providers"

	"github.com/LowGok/my-chef/internal/store"
	"gorm.io/gorm"
)

func TestPlannerWorkerRequiresReviewedPermission(t *testing.T) {
	db, owner := workerStore(t)
	key := store.PlannerPermissionKey{Owner: owner, Lane: "app", Handle: strings.Repeat("a", 32)}
	if err := db.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=?", owner).Scan(&key.Incarnation); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	provider := &counted{}
	service, err := New(db, provider, nil, Options{RequirePlannerPermission: true})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	input := request("Belgium")
	if _, err := service.Start(ctx, owner, "old-client-key", input); !errors.Is(err, store.ErrPlannerPermission) {
		t.Fatalf("legacy admission: %v", err)
	}
	actor := store.PersonalActor{UserID: owner}
	notice, err := service.PreparePlanner(ctx, key, actor, input, false)
	if err != nil {
		t.Fatal(err)
	}
	if notice.Fields.Region != input.Region || len(notice.Fields.Dates) != len(input.Dates) || provider.calls.Load() != 0 {
		t.Fatalf("prepare did not remain local: %+v", notice)
	}
	changed := request("France")
	if _, err := service.AllowPlanner(ctx, key, actor, changed, false, notice.NoticeRevision); !errors.Is(err, store.ErrPlannerPermission) {
		t.Fatalf("changed notice admission: %v", err)
	}
	if _, err := service.AllowPlanner(ctx, key, actor, input, false, notice.NoticeRevision); err != nil {
		t.Fatal(err)
	}
	got, err := service.PlannerStatus(ctx, key)
	if err != nil || got.Operation == nil {
		t.Fatalf("lost response could not recover operation: %+v %v", got, err)
	}
	var row store.Generation
	if err := db.DB.First(&row, "request_key=?", key.Handle).Error; err != nil {
		t.Fatal(err)
	}
	finished := waitOperation(t, service, owner, row.ID)
	if finished.Status != "succeeded" || provider.calls.Load() != 1 {
		t.Fatalf("approved result = %+v after %d calls", finished, provider.calls.Load())
	}
	if _, err := service.AllowPlanner(ctx, key, actor, input, false, notice.NoticeRevision); !errors.Is(err, store.ErrPlannerPermission) {
		t.Fatalf("replayed notice: %v", err)
	}
}

type heldPlannerGenerator struct {
	entered chan struct{}
	release chan struct{}
}

func (g heldPlannerGenerator) Generate(_ context.Context, input domain.GenerationRequest) ([]domain.RecipeContent, error) {
	close(g.entered)
	<-g.release
	return (providers.Fixture{}).Generate(context.Background(), input)
}

func TestPlannerWorkerRejectsLateResults(t *testing.T) {
	t.Run("cancel", func(t *testing.T) { testPlannerLateResult(t, true) })
	t.Run("changed allergies", func(t *testing.T) { testPlannerLateResult(t, false) })
}

func testPlannerLateResult(t *testing.T, cancelPermission bool) {
	t.Helper()
	db, owner := workerStore(t)
	key := store.PlannerPermissionKey{Owner: owner, Lane: "app", Handle: strings.Repeat("b", 32)}
	if err := db.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=?", owner).Scan(&key.Incarnation); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	provider := heldPlannerGenerator{entered: make(chan struct{}), release: make(chan struct{})}
	service, err := New(db, provider, nil, Options{RequirePlannerPermission: true})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	released := false
	defer func() {
		if !released {
			close(provider.release)
		}
	}()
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
	case <-provider.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not begin")
	}
	if cancelPermission {
		state, err := service.CancelPlanner(ctx, key)
		if err != nil || state.State != "cancelled" {
			t.Fatalf("cancel while provider held = %+v, %v", state, err)
		}
	} else if err := db.DB.Exec("UPDATE users SET allergens=? WHERE user_id=?", "sesame", owner).Error; err != nil {
		t.Fatal(err)
	}
	close(provider.release)
	released = true
	var row store.Generation
	if err := db.DB.First(&row, "request_key=?", key.Handle).Error; err != nil {
		t.Fatal(err)
	}
	if final := waitOperation(t, service, owner, row.ID); final.Status != "failed" {
		t.Fatalf("late result published: %+v", final)
	}
	var saved int64
	if err := db.DB.Model(&store.Meal{}).Count(&saved).Error; err != nil || saved != 0 {
		t.Fatalf("late result changed saved meals: %d %v", saved, err)
	}
}

func TestPlannerTerminalizesBeforeAndAtClaim(t *testing.T) {
	for _, phase := range []string{"cancel-queued", "expire-queued", "cancel-at-claim"} {
		t.Run(phase, func(t *testing.T) {
			db, owner := workerStore(t)
			key := store.PlannerPermissionKey{Owner: owner, Lane: "app", Handle: strings.Repeat("c", 32)}
			if err := db.SQL.QueryRow("SELECT incarnation FROM account_incarnations WHERE user_id=?", owner).Scan(&key.Incarnation); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			provider := &counted{}
			service := &Service{
				store: db, provider: provider, ctx: ctx, cancel: cancel,
				options: Options{RequirePlannerPermission: true, Timeout: time.Second, Logger: slog.Default()},
				queue:   make(chan generationTask, 2), plannerJobs: make(map[store.PlannerPermissionKey]*plannerJob),
				plannerEpoch: "test-epoch", plannerClock: time.Now,
			}
			input := request("Belgium")
			actor := store.PersonalActor{UserID: owner}
			admit := func() {
				t.Helper()
				notice, err := service.PreparePlanner(ctx, key, actor, input, false)
				if err != nil {
					t.Fatal(err)
				}
				if phase == "expire-queued" && key.Handle[0] == 'c' {
					if err := db.DB.Exec("UPDATE planner_permissions SET deadline_ns=? WHERE handle=?", time.Now().Add(250*time.Millisecond).UnixNano(), key.Handle).Error; err != nil {
						t.Fatal(err)
					}
				}
				if _, err := service.AllowPlanner(ctx, key, actor, input, false, notice.NoticeRevision); err != nil {
					t.Fatal(err)
				}
			}
			admit()
			task := <-service.queue
			switch phase {
			case "cancel-queued":
				if _, err := service.CancelPlanner(ctx, key); err != nil {
					t.Fatal(err)
				}
			case "expire-queued":
				<-task.Permission.ctx.Done()
			case "cancel-at-claim":
				if err := db.DB.Callback().Update().Before("gorm:update").Register("fixture_cancel_at_claim", func(tx *gorm.DB) {
					if tx.Statement.Context == task.Permission.ctx || tx.Statement.Context.Done() != nil && tx.Statement.Context.Err() == nil {
						task.Permission.cancel()
					}
				}); err != nil {
					t.Fatal(err)
				}
				service.process(task)
				if err := db.DB.Callback().Update().Remove("fixture_cancel_at_claim"); err != nil {
					t.Fatal(err)
				}
			}
			if got := waitOperation(t, service, owner, task.ID); got.Status != "failed" || provider.calls.Load() != 0 {
				t.Fatalf("interrupted operation = %+v after %d calls", got, provider.calls.Load())
			}
			if phase != "cancel-at-claim" {
				service.process(task)
			}
			key.Handle = strings.Repeat("d", 32)
			admit()
			next := <-service.queue
			service.process(next)
			if got := waitOperation(t, service, owner, next.ID); got.Status != "succeeded" || provider.calls.Load() != 1 {
				t.Fatalf("subsequent operation = %+v after %d calls", got, provider.calls.Load())
			}
		})
	}
}
