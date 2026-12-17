package menus

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/LowGok/my-chef/internal/analytics"
	"github.com/LowGok/my-chef/internal/domain"
	"github.com/LowGok/my-chef/internal/providers"
	"github.com/LowGok/my-chef/internal/store"
	"gorm.io/gorm"
)

type Options struct {
	RequirePlannerPermission bool
	Planning                 *store.PlanningPolicy
	PersonalEntitlements     store.PersonalEntitlementReader
	AssetProvider            string
	Lifecycle                *store.LifecycleJournal
	TraceDir                 string
	Shuffle                  func([]string)
	Workers                  int
	QueueLimit               int
	Logger                   *slog.Logger
	Model                    string
	Timeout                  time.Duration
}
type generationTask struct {
	ID         int64
	Permission *plannerJob
}

type imageTask struct {
	Permission *plannerJob
	Owner      int64
	ID         int64
	Content    domain.RecipeContent
}
type Service struct {
	store        *store.Store
	provider     providers.Generator
	images       providers.Images
	options      Options
	ctx          context.Context
	cancel       context.CancelFunc
	mu           sync.Mutex
	closed       bool
	queue        chan generationTask
	imageQueue   chan imageTask
	wg           sync.WaitGroup
	plannerJobs  map[store.PlannerPermissionKey]*plannerJob
	plannerEpoch string
	plannerClock func() time.Time
}

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,100}$`)

func New(db *store.Store, p providers.Generator, images providers.Images, options Options) (*Service, error) {
	if p == nil {
		return nil, errors.New("a recipe provider is required")
	}
	if options.Workers == 0 {
		options.Workers = 2
	}
	if options.QueueLimit == 0 {
		options.QueueLimit = 16
	}
	if options.Timeout == 0 {
		options.Timeout = 120 * time.Second
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	if options.Workers < 1 || options.Workers > 8 || options.QueueLimit < 1 || options.QueueLimit > 64 {
		return nil, errors.New("invalid worker bounds")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{store: db, provider: p, images: images, options: options, ctx: ctx, cancel: cancel, queue: make(chan generationTask, options.QueueLimit), imageQueue: make(chan imageTask, 64),
		plannerJobs: make(map[store.PlannerPermissionKey]*plannerJob), plannerEpoch: cryptorand.Text(), plannerClock: time.Now}
	recoverCtx, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	err := db.DB.WithContext(recoverCtx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&store.Generation{}).Where("status IN ?", []string{"queued", "running"}).Updates(map[string]any{"status": "failed", "stage": "failed", "error_code": "interrupted", "error_message": providers.PublicMessage("interrupted")}).Error; err != nil {
			return err
		}
		return tx.Model(&store.Meal{}).Where("image_status = ?", "pending").Update("image_status", "unavailable").Error
	})
	if err != nil {
		cancel()
		return nil, err
	}
	for range options.Workers {
		s.wg.Go(s.worker)
	}
	for range 2 {
		s.wg.Go(s.imageWorker)
	}
	return s, nil
}
func (s *Service) Close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
}
func (s *Service) Status(ctx context.Context, user, id int64) (domain.Operation, error) {
	if s.options.Planning != nil {
		return s.store.PlanningOperation(ctx, user, id, s.options.Planning)
	}
	var row store.Generation
	err := s.store.DB.WithContext(ctx).Where("id = ? AND user_id = ?", id, user).First(&row).Error
	return row.Operation(), err
}

func (s *Service) Start(ctx context.Context, user int64, key string, input domain.MenuInput) (domain.Operation, error) {
	return s.start(ctx, user, key, input, store.PersonalActor{}, nil, 0)
}

func (s *Service) StartPersonal(ctx context.Context, actor store.PersonalActor, key string, input domain.MenuInput) (domain.Operation, error) {
	return s.start(ctx, actor.UserID, key, input, actor, nil, 0)
}

func (s *Service) StartCorrection(ctx context.Context, user int64, key string, mealID int64) (domain.Operation, error) {
	if mealID < 1 || s.options.Planning == nil {
		return domain.Operation{}, store.ErrPlanningTier
	}
	return s.start(ctx, user, key, domain.MenuInput{}, store.PersonalActor{}, nil, mealID)
}

func (s *Service) start(ctx context.Context, user int64, key string, input domain.MenuInput, actor store.PersonalActor, job *plannerJob, correctionID int64) (domain.Operation, error) {
	if job == nil && s.options.RequirePlannerPermission {
		return domain.Operation{}, store.ErrPlannerPermission
	}
	if (correctionID == 0 && input.Validate() != nil) || !keyPattern.MatchString(key) {
		return domain.Operation{}, providers.Failure("invalid_input")
	}
	payload, _ := json.Marshal(input)
	if correctionID != 0 {
		payload, _ = json.Marshal(struct{ CorrectionMealID int64 }{correctionID})
	}
	hash := sha256.Sum256(payload)
	requestHash := hex.EncodeToString(hash[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return domain.Operation{}, providers.Failure("rate_limited")
	}
	var existing store.Generation
	err := s.store.DB.WithContext(ctx).Where("user_id = ? AND request_key = ?", user, key).First(&existing).Error
	if err == nil {
		if job != nil {
			return domain.Operation{}, store.ErrPlannerPermission
		}
		if existing.RequestHash != requestHash {
			return domain.Operation{}, providers.Failure("conflict")
		}
		if s.options.Planning != nil {
			return s.store.PlanningOperation(ctx, user, existing.ID, s.options.Planning)
		}
		return existing.Operation(), nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Operation{}, err
	}
	if len(s.queue) >= cap(s.queue) {
		return domain.Operation{}, providers.Failure("rate_limited")
	}
	row := store.Generation{UserID: user, Key: key, RequestHash: requestHash, Status: "queued", Stage: "queued", RequestJSON: "{}", CreatedUnix: time.Now().UTC().Unix()}
	err = s.store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var active int64
		if err := tx.Model(&store.Generation{}).Where("user_id = ? AND status IN ?", user, []string{"queued", "running"}).Count(&active).Error; err != nil {
			return err
		}
		if active > 0 {
			return providers.Failure("conflict")
		}
		var owner store.User
		if err := tx.First(&owner, user).Error; err != nil {
			return err
		}
		var allocation *store.PlanningAllocation
		var err error
		if correctionID == 0 {
			allocation, err = s.options.Planning.ReserveGeneration(ctx, tx, user, input)
		} else {
			input, allocation, err = s.options.Planning.ReserveCorrection(ctx, tx, owner, correctionID)
		}
		if err != nil {
			if errors.Is(err, domain.ErrMenuExists) {
				return providers.Failure("menu_exists")
			}
			return err
		}
		today := time.Now().UTC().Format(time.DateOnly)
		if allocation != nil {
			today = allocation.Today
		}
		snapshot := domain.GenerationRequest{MenuInput: input, Preferences: owner.Preferences(), CurrentDate: today}
		if job != nil {
			var err error
			snapshot, err = s.plannerSnapshot(tx, actor, key, input, allocation)
			if err != nil {
				return err
			}
			scope, err := s.plannerScope(snapshot, job.images, correctionID)
			if err != nil {
				return err
			}
			permission, err := store.AdmitPlannerPermissionIn(tx, job.key, scope, s.plannerClock)
			if err != nil {
				return err
			}
			job.deadline = permission.Deadline
			job.preferences = snapshot.Preferences
		} else if correctionID == 0 {
			shuffle := s.options.Shuffle
			if shuffle == nil {
				shuffle = func(d []string) { rand.Shuffle(len(d), func(i, j int) { d[i], d[j] = d[j], d[i] }) }
			}
			snapshot.Favorites, err = store.CaptureFavorites(tx, user, input, shuffle, store.PersonalPlanning{Actor: actor, Entitlements: s.options.PersonalEntitlements, Now: time.Now(), Tier: s.options.Planning})
			if err != nil {
				return err
			}
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		if err := analytics.SaveGenerationCapture(ctx, tx, row.ID); err != nil {
			return err
		}
		snapshot.OperationID = strconv.FormatInt(row.ID, 10)
		persisted := store.GenerationSnapshot{Allocation: allocation, GenerationRequest: snapshot}
		b, e := json.Marshal(persisted)
		if e != nil {
			return e
		}
		return tx.Model(&row).Update("request_json", string(b)).Error
	})
	if err != nil {
		return domain.Operation{}, err
	}
	if job != nil {
		job.ctx, job.cancel = context.WithDeadline(s.ctx, job.deadline)
		job.operationID = row.ID
		job.pending.Store(1)
		s.plannerJobs[job.key] = job
		context.AfterFunc(job.ctx, func() {
			if errors.Is(job.ctx.Err(), context.DeadlineExceeded) {
				_ = s.failed(row.ID, "interrupted")
			}
		})
	}
	select {
	case s.queue <- generationTask{ID: row.ID, Permission: job}:
		return row.Operation(), nil
	case <-s.ctx.Done():
		if job != nil {
			delete(s.plannerJobs, job.key)
			job.cancel()
		}
		_ = s.failed(row.ID, "interrupted")
		return domain.Operation{}, providers.Failure("rate_limited")
	}
}

func (s *Service) worker() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case task := <-s.queue:
			s.process(task)
		}
	}
}
func (s *Service) process(task generationTask) {
	id, job := task.ID, task.Permission
	defer s.finishPlanner(job)
	start := time.Now()
	defer func() {
		if recover() != nil {
			_ = s.failed(id, "internal")
			s.options.Logger.Error("generation worker failed", "operationId", id)
		}
	}()
	parent := s.ctx
	if job != nil {
		parent = job.ctx
	}
	ctx, cancel := context.WithTimeout(parent, s.options.Timeout)
	defer cancel()
	var row store.Generation
	if err := s.store.DB.WithContext(ctx).First(&row, id).Error; err != nil {
		s.failGenerationStart(ctx, id)
		return
	}
	claimed := s.store.DB.WithContext(ctx).Model(&store.Generation{}).Where("id = ? AND status = ?", id, "queued").Updates(map[string]any{"status": "running", "stage": "generating"})
	if claimed.Error != nil || claimed.RowsAffected != 1 {
		if claimed.Error != nil {
			s.failGenerationStart(ctx, id)
		}
		return
	}
	var request domain.GenerationRequest
	if json.Unmarshal([]byte(row.RequestJSON), &request) != nil {
		_ = s.failed(id, "provider_invalid")
		return
	}
	if s.options.Lifecycle != nil {
		tracked, release, err := s.options.Lifecycle.TrackAccountWork(ctx, row.UserID)
		if err != nil {
			s.failGenerationStart(ctx, id)
			return
		}
		defer release()
		ctx = tracked
		if s.options.TraceDir != "" {
			ctx = providers.WithTraceGuard(ctx, func(path string, write func() error) error {
				return s.options.Lifecycle.GuardAccountTrace(ctx, row.UserID, s.options.TraceDir, path, write)
			})
		}
	}
	s.options.Logger.Info("generation stage", "operationId", id, "stage", "generating", "model", s.options.Model)
	ctx = s.withPlannerDispatch(ctx, job)
	providerRequest := plannerProviderRequest(request)
	captured := make(map[string]bool, len(request.Favorites))
	for _, favorite := range request.Favorites {
		captured[favorite.Date] = true
	}
	var recipes []domain.RecipeContent
	var err error
	if len(providerRequest.Dates) > 0 {
		if err := s.plannerDispatch(ctx, job, providers.PlannerTextDispatch); err != nil {
			_ = s.failed(id, "interrupted")
			return
		}
		recipes, err = s.provider.Generate(ctx, providerRequest)
	}
	if err != nil {
		code := "provider_unavailable"
		var providerError *providers.Error
		if errors.As(err, &providerError) {
			code = providerError.Kind
		}
		if errors.Is(err, context.DeadlineExceeded) {
			code = "provider_timeout"
		}
		if s.ctx.Err() != nil || job != nil && job.ctx.Err() != nil {
			code = "interrupted"
		}
		_ = s.failed(id, code)
		return
	}
	if job != nil && ctx.Err() != nil {
		_ = s.failed(id, "interrupted")
		return
	}
	if len(recipes) != len(providerRequest.Dates) {
		_ = s.failed(id, "provider_invalid")
		return
	}
	for _, r := range recipes {
		if r.Validate(request.MenuInput, request.Preferences) != nil {
			_ = s.failed(id, "provider_invalid")
			return
		}
	}
	if err = s.store.DB.WithContext(ctx).Model(&store.Generation{}).Where("id = ? AND user_id = ? AND status = ?", id, row.UserID, "running").Update("stage", "saving").Error; err != nil {
		s.failGenerationStart(ctx, id)
		return
	}
	menu, err := s.publishPlannerMenu(ctx, job, row, request.MenuInput, recipes)
	if err != nil {
		if errors.Is(err, store.ErrPlannerPermission) || job != nil && ctx.Err() != nil {
			_ = s.failed(id, "interrupted")
		} else if errors.Is(err, domain.ErrMenuExists) {
			_ = s.failed(id, "menu_exists")
		} else if errors.Is(err, store.ErrPersonalPermission) {
			_ = s.failed(id, "premium_required")
		} else if errors.Is(err, store.ErrPlanningCorrection) {
			_ = s.failed(id, "correction_unavailable")
		} else if errors.Is(err, store.ErrPlanningTier) || errors.Is(err, store.ErrPlanningTimezone) {
			_ = s.failed(id, "planning_limit")
		} else {
			_ = s.failed(id, "storage_unavailable")
		}
		return
	}
	s.options.Logger.Info("generation stage", "operationId", id, "stage", "finished", "recipes", len(recipes), "durationMs", time.Since(start).Milliseconds())
	generatedIndex := 0
	for _, r := range menu.Recipes {
		if captured[r.Date] {
			continue
		}
		content := recipes[generatedIndex]
		generatedIndex++
		recipeID, e := strconv.ParseInt(r.ID, 10, 64)
		if e != nil {
			continue
		}
		task := imageTask{Owner: row.UserID, ID: recipeID, Content: content, Permission: job}
		if s.images == nil || job != nil && !job.images {
			s.saveImage(task, providers.ImageResult{}, errors.New("image provider unavailable"))
			continue
		}
		if job != nil {
			job.pending.Add(1)
		}
		select {
		case s.imageQueue <- task:
		default:
			s.finishPlanner(job)
			s.saveImage(task, providers.ImageResult{}, errors.New("image queue full"))
		}
	}
}
func (s *Service) failGenerationStart(ctx context.Context, id int64) {
	if ctx.Err() != nil {
		_ = s.failed(id, "interrupted")
		return
	}
	_ = s.failed(id, "storage_unavailable")
}

func (s *Service) failed(id int64, code string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := s.store.DB.WithContext(ctx).Model(&store.Generation{}).Where("id = ? AND status IN ?", id, []string{"queued", "running"}).Updates(map[string]any{"status": "failed", "stage": "failed", "error_code": code, "error_message": providers.PublicMessage(code)})
	if result.Error != nil {
		s.options.Logger.Error("could not record generation outcome", "operationId", id)
	} else if result.RowsAffected == 1 {
		s.options.Logger.Info("generation stage", "operationId", id, "stage", "failed", "code", code)
	}
	return result.Error
}
func (s *Service) imageWorker() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case task := <-s.imageQueue:
			s.processImage(task)
		}
	}
}
func (s *Service) processImage(task imageTask) {
	defer s.finishPlanner(task.Permission)
	defer func() {
		if recover() != nil {
			s.saveImage(task, providers.ImageResult{}, errors.New("image worker failed"))
		}
	}()
	parent := s.ctx
	if task.Permission != nil {
		parent = task.Permission.ctx
	}
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	ctx = s.withPlannerDispatch(ctx, task.Permission)
	if err := s.plannerDispatch(ctx, task.Permission, providers.PlannerImageDispatch); err != nil {
		s.saveImage(task, providers.ImageResult{}, err)
		return
	}
	var intent *store.LifecycleWork
	if s.options.Lifecycle != nil {
		work, err := s.options.Lifecycle.ReserveRecipeImage(ctx, task.Owner, task.ID, assetProviderBinding(s.options.AssetProvider))
		if err != nil {
			s.saveImage(task, providers.ImageResult{}, err)
			return
		}
		intent = &work
		tracked, release, err := s.options.Lifecycle.TrackAccountWork(ctx, task.Owner)
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = s.options.Lifecycle.FinishImageUpload(cleanup, work.ID, false)
			s.saveImage(task, providers.ImageResult{}, err)
			return
		}
		defer release()
		ctx = providers.WithUploadIntent(tracked, work.Target, func(begin context.Context) error {
			if task.Permission != nil {
				return s.options.Lifecycle.BeginPlannerImageUpload(begin, work.ID, work.Target)
			}
			return s.options.Lifecycle.BeginImageUpload(begin, work.ID, work.Target)
		})
	}
	result, err := s.images.Image(ctx, task.Content)
	if task.Permission != nil {
		confirmed := intent != nil && err == nil && result.PublicID == intent.Target
		if err == nil {
			err = s.publishPlannerImage(ctx, task, result, intent)
		}
		if intent != nil {
			persist, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err == nil {
				if finishErr := s.options.Lifecycle.FinishImageUpload(persist, intent.ID, confirmed); finishErr != nil {
					s.options.Logger.Error("could not record published planner image", "mealId", task.ID)
				}
			} else if abandonErr := s.options.Lifecycle.AbandonPlannerImageUpload(persist, intent.ID, confirmed); abandonErr != nil {
				s.options.Logger.Error("could not record abandoned planner image", "mealId", task.ID)
			}
		}
		if err != nil {
			s.saveImage(task, providers.ImageResult{}, err)
		}
		return
	}
	if intent != nil {
		confirmed := err == nil && result.PublicID == intent.Target
		persist, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		saveErr := s.options.Lifecycle.FinishImageUpload(persist, intent.ID, confirmed)
		cancel()
		if err == nil && (!confirmed || saveErr != nil) {
			err = providers.Failure("provider_invalid")
			result = providers.ImageResult{}
		}
	}
	s.saveImage(task, result, err)
}
func validPlannedImage(result providers.ImageResult) bool {
	u, err := url.Parse(result.URL)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && result.PublicID != ""
}

func (s *Service) saveImage(task imageTask, result providers.ImageResult, imageError error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	updates := map[string]any{"image_status": "unavailable"}
	if imageError == nil && validPlannedImage(result) {
		updates = map[string]any{"image_status": "ready", "recipeimg": result.URL, "cloudinary_public_id": result.PublicID}
	}
	code := ""
	var failure *providers.Error
	if errors.As(imageError, &failure) {
		code = failure.Kind
	} else if imageError != nil {
		code = "image_unavailable"
	}
	s.options.Logger.Info("recipe image stage", "mealId", task.ID, "stage", updates["image_status"], "code", code)
	if err := s.store.DB.WithContext(ctx).Model(&store.Meal{}).Where("meal_id = ? AND creator_id = ? AND image_status = ?", task.ID, task.Owner, "pending").Updates(updates).Error; err != nil {
		s.options.Logger.Error("could not record image outcome", "mealId", task.ID)
	}
}

func assetProviderBinding(value string) string {
	if value == "" {
		return "fixture"
	}
	return value
}
