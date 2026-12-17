package menus

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LowGok/my-chef/internal/domain"
	"github.com/LowGok/my-chef/internal/providers"
	"github.com/LowGok/my-chef/internal/store"
	"gorm.io/gorm"
)

const plannerNoticeRevision = "planner-v1"

type plannerJob struct {
	mu          sync.Mutex
	key         store.PlannerPermissionKey
	operationID int64
	images      bool
	deadline    time.Time
	preferences domain.Preferences
	ctx         context.Context
	cancel      context.CancelFunc
	pending     atomic.Int32
}

func (s *Service) PreparePlanner(ctx context.Context, key store.PlannerPermissionKey, actor store.PersonalActor, input domain.MenuInput, images bool) (domain.PlannerNotice, error) {
	return s.preparePlanner(ctx, key, actor, input, images, 0)
}

func (s *Service) PreparePlannerCorrection(ctx context.Context, key store.PlannerPermissionKey, actor store.PersonalActor, mealID int64, images bool) (domain.PlannerNotice, error) {
	if mealID < 1 || s.options.Planning == nil {
		return domain.PlannerNotice{}, store.ErrPlanningTier
	}
	return s.preparePlanner(ctx, key, actor, domain.MenuInput{}, images, mealID)
}

func (s *Service) preparePlanner(ctx context.Context, key store.PlannerPermissionKey, actor store.PersonalActor, input domain.MenuInput, images bool, correctionID int64) (domain.PlannerNotice, error) {
	if actor.UserID != key.Owner || (correctionID == 0 && input.Validate() != nil) || images && s.images == nil {
		return domain.PlannerNotice{}, store.ErrPlannerPermission
	}
	var snapshot domain.GenerationRequest
	err := s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var allocation *store.PlanningAllocation
		var err error
		if correctionID != 0 {
			var owner store.User
			if err := tx.First(&owner, actor.UserID).Error; err != nil {
				return err
			}
			input, allocation, err = s.options.Planning.ReserveCorrection(ctx, tx, owner, correctionID)
		} else if s.options.Planning != nil {
			allocation, err = s.options.Planning.ReserveGeneration(ctx, tx, actor.UserID, input)
		}
		if err != nil {
			return err
		}
		snapshot, err = s.plannerSnapshot(tx, actor, key.Handle, input, allocation)
		return err
	})
	if err != nil {
		return domain.PlannerNotice{}, err
	}
	scope, err := s.plannerScope(snapshot, images, correctionID)
	if err != nil {
		return domain.PlannerNotice{}, err
	}
	permission, err := s.store.PreparePlannerPermission(ctx, key, scope, s.options.Timeout, s.plannerClock)
	recipients, stages := []string{"Google Gemini"}, []string{"generate recipes"}
	if images {
		recipients = append(recipients, "Cloudinary")
		stages = append(stages, "generate images", "store generated images")
	}
	return domain.PlannerNotice{
		State: string(permission.State), NoticeRevision: scope.NoticeRevision, Deadline: permission.Deadline,
		Fields: plannerProviderRequest(snapshot).PlannerFields(), Recipients: recipients, Stages: stages,
	}, err
}

func (s *Service) AllowPlanner(ctx context.Context, key store.PlannerPermissionKey, actor store.PersonalActor, input domain.MenuInput, images bool, revision string) (domain.PlannerRequestStatus, error) {
	return s.allowPlanner(ctx, key, actor, input, images, revision, 0)
}

func (s *Service) AllowPlannerCorrection(ctx context.Context, key store.PlannerPermissionKey, actor store.PersonalActor, mealID int64, images bool, revision string) (domain.PlannerRequestStatus, error) {
	if mealID < 1 || s.options.Planning == nil {
		return domain.PlannerRequestStatus{}, store.ErrPlanningTier
	}
	return s.allowPlanner(ctx, key, actor, domain.MenuInput{}, images, revision, mealID)
}

func (s *Service) allowPlanner(ctx context.Context, key store.PlannerPermissionKey, actor store.PersonalActor, input domain.MenuInput, images bool, revision string, correctionID int64) (domain.PlannerRequestStatus, error) {
	if actor.UserID != key.Owner || revision != plannerNoticeRevision || images && s.images == nil {
		return domain.PlannerRequestStatus{}, store.ErrPlannerPermission
	}
	job := &plannerJob{key: key, images: images}
	operation, err := s.start(ctx, key.Owner, key.Handle, input, actor, job, correctionID)
	if err != nil {
		return domain.PlannerRequestStatus{}, err
	}
	return domain.PlannerRequestStatus{State: string(store.PlannerPermissionAdmitted), Deadline: &job.deadline, Operation: &operation}, nil
}

func (s *Service) PlannerStatus(ctx context.Context, key store.PlannerPermissionKey) (domain.PlannerRequestStatus, error) {
	permission, err := s.store.PlannerPermissionStatus(ctx, key, s.plannerClock)
	if err != nil {
		return domain.PlannerRequestStatus{}, err
	}
	status := domain.PlannerRequestStatus{State: string(permission.State)}
	if !permission.Deadline.IsZero() {
		status.Deadline = &permission.Deadline
	}
	if permission.State == store.PlannerPermissionPrepared || permission.Deadline.IsZero() {
		return status, nil
	}
	var row store.Generation
	err = s.store.DB.WithContext(ctx).Where("user_id=? AND request_key=?", key.Owner, key.Handle).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if permission.State == store.PlannerPermissionAdmitted {
			status.State = "interrupted"
		}
		return status, nil
	}
	if err != nil {
		return domain.PlannerRequestStatus{}, err
	}
	operation := row.Operation()
	status.Operation = &operation
	if permission.State == store.PlannerPermissionAdmitted && s.plannerJob(key) == nil {
		status.State = "interrupted"
		if operation.Status == "succeeded" {
			status.State = "completed"
		}
	}
	return status, nil
}

func (s *Service) CancelPlanner(ctx context.Context, key store.PlannerPermissionKey) (domain.PlannerRequestStatus, error) {
	// If there is no queued job, close the store permission while admission
	// still waits outside the service lock. Otherwise use the operation fence.
	s.mu.Lock()
	job := s.plannerJobs[key]
	var err error
	if job == nil {
		_, err = s.store.CancelPlannerPermission(ctx, key, s.plannerClock)
		s.mu.Unlock()
	} else {
		s.mu.Unlock()
		if job.key.Lane == store.PublicNativeLane {
			// A public provider owns this job lock while draining its socket.
			// Signal the exact job before waiting, then commit cancellation.
			job.cancel()
		}
		job.mu.Lock()
		_, err = s.store.CancelPlannerPermission(ctx, key, s.plannerClock)
		if err == nil {
			job.cancel()
			err = s.failed(job.operationID, "interrupted")
		}
		job.mu.Unlock()
	}
	if err != nil {
		return domain.PlannerRequestStatus{}, err
	}
	return s.PlannerStatus(ctx, key)
}

func (s *Service) plannerJob(key store.PlannerPermissionKey) *plannerJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.plannerJobs[key]
}

func (s *Service) finishPlanner(job *plannerJob) {
	if job != nil && job.pending.Add(-1) == 0 {
		s.mu.Lock()
		delete(s.plannerJobs, job.key)
		s.mu.Unlock()
		job.cancel()
	}
}

func (s *Service) plannerSnapshot(tx *gorm.DB, actor store.PersonalActor, handle string, input domain.MenuInput, allocation *store.PlanningAllocation) (domain.GenerationRequest, error) {
	now := s.plannerClock()
	// Keep favorite assignment stable between disclosure and admission. As in
	// the ordinary planner, different requests can assign open dates differently.
	shuffle := func(dates []string) {
		sort.Slice(dates, func(i, j int) bool {
			a, b := sha256.Sum256([]byte(handle+dates[i])), sha256.Sum256([]byte(handle+dates[j]))
			return bytes.Compare(a[:], b[:]) < 0
		})
	}
	var favorites []domain.PlannedFavorite
	if allocation == nil || allocation.CorrectionMealID == 0 {
		var err error
		favorites, err = store.CaptureFavorites(tx, actor.UserID, input, shuffle, store.PersonalPlanning{
			Actor: actor, Entitlements: s.options.PersonalEntitlements, Now: now, Tier: s.options.Planning,
		})
		if err != nil {
			return domain.GenerationRequest{}, err
		}
	}
	var owner store.User
	if err := tx.First(&owner, actor.UserID).Error; err != nil {
		return domain.GenerationRequest{}, err
	}
	today := now.UTC().Format(time.DateOnly)
	if allocation != nil {
		today = allocation.Today
	}
	return domain.GenerationRequest{MenuInput: input, Preferences: owner.Preferences(), CurrentDate: today, Favorites: favorites}, nil
}

func (s *Service) plannerScope(snapshot domain.GenerationRequest, images bool, correctionID int64) (store.PlannerPermissionScope, error) {
	body, err := json.Marshal(struct {
		domain.GenerationRequest
		CorrectionMealID int64 `json:"correctionMealId,omitempty"`
	}{GenerationRequest: snapshot, CorrectionMealID: correctionID})
	if err != nil {
		return store.PlannerPermissionScope{}, err
	}
	// Include the process epoch so restore or restart cannot reactivate
	// a prepared permission from an earlier worker instance.
	body = append(body, s.plannerEpoch...)
	scope := store.PlannerPermissionScope{
		NoticeRevision: plannerNoticeRevision, FieldsDigest: sha256.Sum256(body),
		Recipients: "gemini", Stages: store.PlannerStageText,
	}
	if images {
		scope.Recipients = "gemini,cloudinary"
		scope.Stages |= store.PlannerStageImage | store.PlannerStageUpload
	}
	return scope, nil
}

func plannerProviderRequest(snapshot domain.GenerationRequest) domain.GenerationRequest {
	dates := make([]string, 0, len(snapshot.Dates))
	saved := make(map[string]bool, len(snapshot.Favorites))
	for _, favorite := range snapshot.Favorites {
		saved[favorite.Date] = true
	}
	for _, date := range snapshot.Dates {
		if !saved[date] {
			dates = append(dates, date)
		}
	}
	snapshot.Favorites, snapshot.FavoriteRevisions, snapshot.Dates = nil, nil, dates
	return snapshot
}

func (s *Service) plannerDispatch(ctx context.Context, job *plannerJob, stage providers.PlannerDispatchStage) error {
	if job == nil {
		if s.options.RequirePlannerPermission {
			return store.ErrPlannerPermission
		}
		return nil
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	return s.checkPlannerDispatchLocked(ctx, job, stage)
}

func (s *Service) checkPlannerDispatchLocked(ctx context.Context, job *plannerJob, stage providers.PlannerDispatchStage) error {
	if job.ctx.Err() != nil || ctx.Err() != nil ||
		(stage == providers.PlannerImageDispatch || stage == providers.PlannerUploadDispatch) && !job.images {
		return store.ErrPlannerPermission
	}
	return s.store.DB.WithContext(ctx).Transaction(s.plannerPublication(job))
}

func (s *Service) beginPublicPlannerSubmission(ctx context.Context, stop context.CancelFunc, job *plannerJob, stage providers.PlannerDispatchStage) (func(), error) {
	end, granted := s.store.BeginPublicProviderSubmission(stop)
	if !granted {
		return nil, store.ErrPlannerPermission
	}
	job.mu.Lock()
	release := func() {
		job.mu.Unlock()
		end()
	}
	if err := s.checkPlannerDispatchLocked(ctx, job, stage); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (s *Service) withPlannerDispatch(ctx context.Context, job *plannerJob) context.Context {
	if job == nil {
		return ctx
	}
	if job.key.Lane == store.PublicNativeLane {
		return providers.WithPlannerSubmission(ctx, func(request context.Context, stop context.CancelFunc, stage providers.PlannerDispatchStage) (func(), error) {
			return s.beginPublicPlannerSubmission(request, stop, job, stage)
		})
	}
	return providers.WithPlannerDispatch(ctx, func(stage providers.PlannerDispatchStage) error {
		return s.plannerDispatch(ctx, job, stage)
	})
}

func (s *Service) publishPlannerMenu(ctx context.Context, job *plannerJob, row store.Generation, input domain.MenuInput, recipes []domain.RecipeContent) (domain.Menu, error) {
	if job == nil {
		return s.store.SaveMenuForPlan(ctx, row.UserID, row.ID, input, recipes, s.options.PersonalEntitlements, s.options.Planning)
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	return s.store.SavePermittedMenuForPlan(ctx, row.UserID, row.ID, input, recipes, s.options.PersonalEntitlements, s.options.Planning, s.plannerPublication(job))
}

func (s *Service) plannerPublication(job *plannerJob) func(*gorm.DB) error {
	return func(tx *gorm.DB) error {
		if job.ctx.Err() != nil {
			return store.ErrPlannerPermission
		}
		var user store.User
		if err := tx.First(&user, job.key.Owner).Error; err != nil {
			return err
		}
		if !reflect.DeepEqual(user.Preferences(), job.preferences) {
			return store.ErrPlannerPermission
		}
		return store.CheckPlannerPublication(tx, job.key, job.deadline, s.plannerClock)
	}
}

func (s *Service) publishPlannerImage(ctx context.Context, task imageTask, result providers.ImageResult, intent *store.LifecycleWork) error {
	if !validPlannedImage(result) {
		return providers.Failure("provider_invalid")
	}
	if intent != nil {
		if intent.Target != result.PublicID {
			return providers.Failure("provider_invalid")
		}
		if err := s.options.Lifecycle.CheckPlannerImageUpload(ctx, intent.ID, intent.Target); err != nil {
			return err
		}
	}
	job := task.Permission
	job.mu.Lock()
	defer job.mu.Unlock()
	return s.store.SavePermittedPlannerImage(ctx, task.Owner, task.ID, result.PublicID, result.URL, s.plannerPublication(job))
}
