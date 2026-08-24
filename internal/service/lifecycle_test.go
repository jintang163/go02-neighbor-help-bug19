package service_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go02-neighbor-help/internal/auth"
	"go02-neighbor-help/internal/model"
	"go02-neighbor-help/internal/service"
	"go02-neighbor-help/internal/store"
)

type synchronizedTaskStore struct {
	store.Store
	mu      sync.Mutex
	entered int
	allIn   chan struct{}
}

var (
	errRequesterCreditWrite = errors.New("credit store write failed for requester: durable log unavailable")
	errHelperCreditWrite    = errors.New("credit store write failed for helper: durable log unavailable")
	errPostStatusWrite      = errors.New("post store write failed during mark complete: disk sync unavailable")
	errReviewCreditWrite    = errors.New("credit store write failed for reviewed user: ledger unavailable")
	errReportCreditWrite    = errors.New("credit store write failed for reported user: penalty ledger unavailable")
	errCancelPostWrite      = errors.New("post store write failed during task cancellation: storage unavailable")
	errCancelAppWrite       = errors.New("application store write failed during post cancellation: storage unavailable")
	errCancelCreditWrite    = errors.New("credit store write failed during task cancellation: ledger unavailable")
	errSecondCancelAppWrite = errors.New("second application write failed during post cancellation: storage unavailable")
	errReportPostCreditWrite = errors.New("credit store write failed for reported post author: penalty ledger unavailable")
)

type failPostUpdateStore struct{ store.Store }

func (s *failPostUpdateStore) UpdatePost(ctx context.Context, post model.HelpPost) (model.HelpPost, error) {
	return model.HelpPost{}, errPostStatusWrite
}

type failCancelPostStore struct{ store.Store }

func (s *failCancelPostStore) UpdatePost(ctx context.Context, post model.HelpPost) (model.HelpPost, error) {
	return model.HelpPost{}, errCancelPostWrite
}

type failCancelApplicationStore struct{ store.Store }

func (s *failCancelApplicationStore) UpdateApplication(ctx context.Context, app model.Application) (model.Application, error) {
	return model.Application{}, errCancelAppWrite
}

type failCancelCreditStore struct{ store.Store }

func (s *failCancelCreditStore) ApplyCredit(ctx context.Context, userID string, delta int, reason model.CreditReason, relatedID, note string) (model.User, model.CreditLog, error) {
	return model.User{}, model.CreditLog{}, errCancelCreditWrite
}

type failSecondCancelApplicationStore struct {
	store.Store
	mu    sync.Mutex
	calls int
}

func (s *failSecondCancelApplicationStore) UpdateApplication(ctx context.Context, app model.Application) (model.Application, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 2 {
		return model.Application{}, errSecondCancelAppWrite
	}
	return s.Store.UpdateApplication(ctx, app)
}

type failReviewCreditStore struct{ store.Store }

func (s *failReviewCreditStore) ApplyCredit(ctx context.Context, userID string, delta int, reason model.CreditReason, relatedID, note string) (model.User, model.CreditLog, error) {
	return model.User{}, model.CreditLog{}, errReviewCreditWrite
}

type failReportCreditStore struct{ store.Store }

func (s *failReportCreditStore) ApplyCredit(ctx context.Context, userID string, delta int, reason model.CreditReason, relatedID, note string) (model.User, model.CreditLog, error) {
	return model.User{}, model.CreditLog{}, errReportCreditWrite
}

type failReportPostCreditStore struct{ store.Store }

func (s *failReportPostCreditStore) ApplyCredit(ctx context.Context, userID string, delta int, reason model.CreditReason, relatedID, note string) (model.User, model.CreditLog, error) {
	return model.User{}, model.CreditLog{}, errReportPostCreditWrite
}

// failFirstCreditStore 让 ApplyCredit 第一次调用即失败，用于验证帮助方信用写入
// 失败时不会留下任何部分提交（此时尚未推进任务/帖子终态，也无需冲销）。
type failFirstCreditStore struct {
	store.Store
	mu    sync.Mutex
	calls int
}

func (s *failFirstCreditStore) ApplyCredit(ctx context.Context, userID string, delta int, reason model.CreditReason, relatedID, note string) (model.User, model.CreditLog, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 1 {
		return model.User{}, model.CreditLog{}, errHelperCreditWrite
	}
	return s.Store.ApplyCredit(ctx, userID, delta, reason, relatedID, note)
}

type failSecondCreditStore struct {
	store.Store
	mu    sync.Mutex
	calls int
}

func (s *failSecondCreditStore) ApplyCredit(ctx context.Context, userID string, delta int, reason model.CreditReason, relatedID, note string) (model.User, model.CreditLog, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 2 {
		return model.User{}, model.CreditLog{}, errRequesterCreditWrite
	}
	return s.Store.ApplyCredit(ctx, userID, delta, reason, relatedID, note)
}

// cancelOnSecondCreditStore 让第二次 ApplyCredit（求助方信用写入）在落库前
// 取消请求 ctx，精确复现“帮助方信用已加、求助方尚未写入时请求被取消”的场景：
// 第二次 ApplyCredit 因 ctx.Err() 返回 context.Canceled，而第一次（帮助方 +2）
// 已经落账。用来验证冲销写回脱离请求取消语境后能把帮助方信用回退到原值，
// 不留下单边信用，且后续可安全重试。
type cancelOnSecondCreditStore struct {
	store.Store
	mu     sync.Mutex
	calls  int
	cancel context.CancelFunc
}

func (s *cancelOnSecondCreditStore) ApplyCredit(ctx context.Context, userID string, delta int, reason model.CreditReason, relatedID, note string) (model.User, model.CreditLog, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 2 {
		s.cancel()
		if err := ctx.Err(); err != nil {
			return model.User{}, model.CreditLog{}, err
		}
		return model.User{}, model.CreditLog{}, context.Canceled
	}
	return s.Store.ApplyCredit(ctx, userID, delta, reason, relatedID, note)
}

func newSynchronizedTaskStore(base store.Store) *synchronizedTaskStore {
	return &synchronizedTaskStore{Store: base, allIn: make(chan struct{})}
}

// ConfirmTaskStart 是 ConfirmStart 的真正临界区入口。这里用屏障制造并发：
// 两个参与方都进入后才开始各自调用底层 store，从而真正触发“先后进入、
// 各自回写”的竞争窗口，用来验证 MemoryStore.ConfirmTaskStart 的原子性。
func (s *synchronizedTaskStore) ConfirmTaskStart(ctx context.Context, taskID, actorID string, asAdmin bool) (model.Task, bool, error) {
	s.mu.Lock()
	s.entered++
	if s.entered == 2 {
		close(s.allIn)
	}
	s.mu.Unlock()
	select {
	case <-s.allIn:
	case <-ctx.Done():
		return model.Task{}, false, ctx.Err()
	}
	return s.Store.ConfirmTaskStart(ctx, taskID, actorID, asAdmin)
}

func setup(t *testing.T) (context.Context, *service.Services, *store.MemoryStore) {
	t.Helper()
	ctx := context.Background()
	mem := store.NewMemoryStore(time.Now, nil)
	hasher := auth.NewPasswordHasher()
	sessions := auth.NewSessionManager(time.Hour)
	svc := service.NewServices(mem, hasher, sessions, nil, 10)
	return ctx, svc, mem
}

func mustUser(t *testing.T, ctx context.Context, svc *service.Services, name string) model.User {
	t.Helper()
	out, err := svc.Auth.Register(ctx, model.UserInput{
		Username: name, Password: name + "1234", DisplayName: name, Role: model.RoleResident,
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := svc.User.GetByID(ctx, out.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestMatchAndMutualReview(t *testing.T) {
	ctx, svc, _ := setup(t)
	alice := mustUser(t, ctx, svc, "alice")
	bob := mustUser(t, ctx, svc, "bob")

	post, err := svc.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "帮取快递", Content: "2 号楼门口两个包裹", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if post.Status != model.PostOpen {
		t.Fatalf("want open, got %s", post.Status)
	}

	if _, err := svc.Match.Apply(ctx, alice, post.ID, model.ApplyInput{}); err == nil {
		t.Fatal("should not apply to own post")
	}

	app, err := svc.Match.Apply(ctx, bob, post.ID, model.ApplyInput{Message: "我去取"})
	if err != nil {
		t.Fatal(err)
	}

	tv, err := svc.Match.Accept(ctx, alice, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tv.HelperID != bob.ID || tv.RequesterID != alice.ID {
		t.Fatalf("roles mismatch: %+v", tv.Task)
	}

	if _, err := svc.Task.ConfirmStart(ctx, alice, tv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Task.ConfirmStart(ctx, bob, tv.ID); err != nil {
		t.Fatal(err)
	}
	started, err := svc.Task.Get(ctx, alice, tv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != model.TaskInProgress {
		t.Fatalf("want in_progress, got %s", started.Status)
	}

	if _, err := svc.Task.MarkComplete(ctx, alice, tv.ID); err == nil {
		t.Fatal("requester should not mark complete")
	}
	if _, err := svc.Task.MarkComplete(ctx, bob, tv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Task.ConfirmComplete(ctx, alice, tv.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Review.Submit(ctx, alice, tv.ID, model.ReviewInput{Score: 5, Tags: []string{"kind"}, Comment: "很热心"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Review.Submit(ctx, alice, tv.ID, model.ReviewInput{Score: 5, Tags: []string{"kind"}}); err == nil {
		t.Fatal("duplicate review should fail")
	}
	if _, err := svc.Review.Submit(ctx, bob, tv.ID, model.ReviewInput{Score: 4, Tags: []string{"punctual"}}); err != nil {
		t.Fatal(err)
	}

	bob2, _ := svc.User.GetByID(ctx, bob.ID)
	if bob2.CreditScore <= model.CreditInitial {
		t.Fatalf("helper credit should increase, got %d", bob2.CreditScore)
	}
	if bob2.HelpCount != 1 {
		t.Fatalf("help count=%d", bob2.HelpCount)
	}
}

func TestUrgentRequiresCredit(t *testing.T) {
	ctx, svc, mem := setup(t)
	alice := mustUser(t, ctx, svc, "alice")
	alice.CreditScore = 30
	if _, err := mem.UpdateUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	alice, _ = svc.User.GetByID(ctx, alice.ID)
	_, err := svc.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryOther, Urgency: model.UrgencyUrgent,
		Title: "紧急求助", Content: "需要马上有人帮忙", Publish: true,
	})
	if err != model.ErrCreditRestricted {
		t.Fatalf("want credit restricted, got %v", err)
	}
}

func TestOfferMatchRoles(t *testing.T) {
	ctx, svc, _ := setup(t)
	alice := mustUser(t, ctx, svc, "alice")
	bob := mustUser(t, ctx, svc, "bob")
	post, err := svc.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostOffer, Category: model.CategoryGrocery, Urgency: model.UrgencyLow,
		Title: "周末可买菜", Content: "同栋可代买", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := svc.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	if err != nil {
		t.Fatal(err)
	}
	tv, err := svc.Match.Accept(ctx, alice, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if tv.HelperID != alice.ID || tv.RequesterID != bob.ID {
		t.Fatalf("offer post should keep author as helper: %+v", tv.Task)
	}
}

func TestLoginRejectsBadPassword(t *testing.T) {
	ctx, svc, _ := setup(t)
	_ = mustUser(t, ctx, svc, "dave")
	_, err := svc.Auth.Login(ctx, model.LoginInput{Username: "dave", Password: "nope"})
	if err != model.ErrInvalidCredentials {
		t.Fatalf("got %v", err)
	}
}

func TestReviewTagMismatch(t *testing.T) {
	in := model.ReviewInput{Score: 5, Tags: []string{"late"}}
	if err := in.Validate(); err != model.ErrInvalidReviewTags {
		t.Fatalf("got %v", err)
	}
}

func TestCancelAfterStartDeductsCredit(t *testing.T) {
	ctx, svc, _ := setup(t)
	alice := mustUser(t, ctx, svc, "alice")
	bob := mustUser(t, ctx, svc, "bob")
	post, _ := svc.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryPet, Urgency: model.UrgencyNormal,
		Title: "照看猫咪", Content: "出门半天", Publish: true,
	})
	app, _ := svc.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	tv, _ := svc.Match.Accept(ctx, alice, app.ID)
	_, _ = svc.Task.ConfirmStart(ctx, alice, tv.ID)
	_, _ = svc.Task.ConfirmStart(ctx, bob, tv.ID)
	before, _ := svc.User.GetByID(ctx, bob.ID)
	if _, err := svc.Task.Cancel(ctx, bob, tv.ID, model.CancelInput{Reason: "临时有事"}); err != nil {
		t.Fatal(err)
	}
	after, _ := svc.User.GetByID(ctx, bob.ID)
	if after.CreditScore != before.CreditScore-3 {
		t.Fatalf("credit %d -> %d", before.CreditScore, after.CreditScore)
	}
}

func TestConcurrentConfirmStartActivatesTask(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemoryStore(time.Now, nil)
	hasher := auth.NewPasswordHasher()
	sessions := auth.NewSessionManager(time.Hour)
	setupServices := service.NewServices(mem, hasher, sessions, nil, 10)
	alice := mustUser(t, ctx, setupServices, "alice")
	bob := mustUser(t, ctx, setupServices, "bob")

	post, err := setupServices.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "并发确认开始", Content: "双方同时确认后应立即开始", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := setupServices.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	if err != nil {
		t.Fatal(err)
	}
	task, err := setupServices.Match.Accept(ctx, alice, app.ID)
	if err != nil {
		t.Fatal(err)
	}

	coordinated := newSynchronizedTaskStore(mem)
	concurrentServices := service.NewServices(coordinated, hasher, sessions, nil, 10)
	results := make(chan error, 2)
	go func() {
		_, err := concurrentServices.Task.ConfirmStart(ctx, alice, task.ID)
		results <- err
	}()
	go func() {
		_, err := concurrentServices.Task.ConfirmStart(ctx, bob, task.ID)
		results <- err
	}()
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatalf("confirm start failed: %v", err)
		}
	}

	stored, err := mem.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != model.TaskInProgress || !stored.RequesterStarted || !stored.HelperStarted {
		t.Fatalf("both confirmations succeeded but task was not activated: status=%s requester_started=%t helper_started=%t", stored.Status, stored.RequesterStarted, stored.HelperStarted)
	}
}

func TestConfirmCompleteFailureKeepsWorkflowRetryable(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	alice := mustUser(t, ctx, setupServices, "alice")
	bob := mustUser(t, ctx, setupServices, "bob")
	post, err := setupServices.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "确认完成失败恢复", Content: "信用记录失败后仍应可以重试", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := setupServices.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	if err != nil {
		t.Fatal(err)
	}
	task, err := setupServices.Match.Accept(ctx, alice, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setupServices.Task.ConfirmStart(ctx, alice, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := setupServices.Task.ConfirmStart(ctx, bob, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := setupServices.Task.MarkComplete(ctx, bob, task.ID); err != nil {
		t.Fatal(err)
	}

	aliceBefore, err := mem.GetUserByID(ctx, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	bobBefore, err := mem.GetUserByID(ctx, bob.ID)
	if err != nil {
		t.Fatal(err)
	}
	failing := &failSecondCreditStore{Store: mem}
	failingServices := service.NewServices(failing, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, completionErr := failingServices.Task.ConfirmComplete(ctx, alice, task.ID)
	if !errors.Is(completionErr, errRequesterCreditWrite) {
		t.Fatalf("want requester credit failure %q, got %v", errRequesterCreditWrite, completionErr)
	}

	storedTask, err := mem.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	storedPost, err := mem.GetPost(ctx, post.ID)
	if err != nil {
		t.Fatal(err)
	}
	aliceAfter, err := mem.GetUserByID(ctx, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	bobAfter, err := mem.GetUserByID(ctx, bob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedTask.Status != model.TaskPendingConfirm || storedPost.Status != model.PostPendingConfirm || aliceAfter.CreditScore != aliceBefore.CreditScore || bobAfter.CreditScore != bobBefore.CreditScore {
		t.Fatalf("failed completion left partial state: task=%s post=%s requester_credit=%d->%d helper_credit=%d->%d error=%v", storedTask.Status, storedPost.Status, aliceBefore.CreditScore, aliceAfter.CreditScore, bobBefore.CreditScore, bobAfter.CreditScore, completionErr)
	}

	// 失败后用正常 store 重试，应能顺利完成：任务/帖子变 completed，双方信用分各加一次。
	retry, err := setupServices.Task.ConfirmComplete(ctx, alice, task.ID)
	if err != nil {
		t.Fatalf("retry confirm complete failed: %v", err)
	}
	if retry.Status != model.TaskCompleted {
		t.Fatalf("retry want completed, got %s", retry.Status)
	}
	bobFinal, _ := setupServices.User.GetByID(ctx, bob.ID)
	aliceFinal, _ := setupServices.User.GetByID(ctx, alice.ID)
	if bobFinal.CreditScore != bobBefore.CreditScore+2 {
		t.Fatalf("retry helper credit want %d, got %d", bobBefore.CreditScore+2, bobFinal.CreditScore)
	}
	if aliceFinal.CreditScore != aliceBefore.CreditScore+1 {
		t.Fatalf("retry requester credit want %d, got %d", aliceBefore.CreditScore+1, aliceFinal.CreditScore)
	}
}

func TestConfirmCompleteHelperCreditFailureKeepsWorkflowRetryable(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	alice := mustUser(t, ctx, setupServices, "alice")
	bob := mustUser(t, ctx, setupServices, "bob")
	post, err := setupServices.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "帮助方信用失败恢复", Content: "帮助方信用记录失败后仍应可以重试", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := setupServices.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	if err != nil {
		t.Fatal(err)
	}
	task, err := setupServices.Match.Accept(ctx, alice, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = setupServices.Task.ConfirmStart(ctx, alice, task.ID)
	_, _ = setupServices.Task.ConfirmStart(ctx, bob, task.ID)
	_, _ = setupServices.Task.MarkComplete(ctx, bob, task.ID)

	aliceBefore, _ := mem.GetUserByID(ctx, alice.ID)
	bobBefore, _ := mem.GetUserByID(ctx, bob.ID)

	// 第一次 ApplyCredit 即失败：帮助方信用尚未落账，不应有部分提交，也无需冲销。
	failing := &failFirstCreditStore{Store: mem}
	failingServices := service.NewServices(failing, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, completionErr := failingServices.Task.ConfirmComplete(ctx, alice, task.ID)
	if !errors.Is(completionErr, errHelperCreditWrite) {
		t.Fatalf("want helper credit failure %q, got %v", errHelperCreditWrite, completionErr)
	}

	storedTask, _ := mem.GetTask(ctx, task.ID)
	storedPost, _ := mem.GetPost(ctx, post.ID)
	aliceAfter, _ := mem.GetUserByID(ctx, alice.ID)
	bobAfter, _ := mem.GetUserByID(ctx, bob.ID)
	if storedTask.Status != model.TaskPendingConfirm || storedPost.Status != model.PostPendingConfirm || aliceAfter.CreditScore != aliceBefore.CreditScore || bobAfter.CreditScore != bobBefore.CreditScore {
		t.Fatalf("helper-credit failure left partial state: task=%s post=%s requester_credit=%d->%d helper_credit=%d->%d error=%v", storedTask.Status, storedPost.Status, aliceBefore.CreditScore, aliceAfter.CreditScore, bobBefore.CreditScore, bobAfter.CreditScore, completionErr)
	}
}

func TestConfirmCompleteCancelBetweenCreditsRollsBackHelper(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	alice := mustUser(t, ctx, setupServices, "alice")
	bob := mustUser(t, ctx, setupServices, "bob")
	post, err := setupServices.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "确认完成中途取消", Content: "帮助方已加信用后请求取消不能留下单边信用", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := setupServices.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	if err != nil {
		t.Fatal(err)
	}
	task, err := setupServices.Match.Accept(ctx, alice, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = setupServices.Task.ConfirmStart(ctx, alice, task.ID)
	_, _ = setupServices.Task.ConfirmStart(ctx, bob, task.ID)
	_, _ = setupServices.Task.MarkComplete(ctx, bob, task.ID)

	aliceBefore, _ := mem.GetUserByID(ctx, alice.ID)
	bobBefore, _ := mem.GetUserByID(ctx, bob.ID)

	// 第二次 ApplyCredit（求助方信用写入）在落库前取消请求 ctx，精确复现
	// “帮助方信用已加 2、求助方尚未写入时请求被取消”的窗口。
	cancelCtx, cancel := context.WithCancel(ctx)
	failing := &cancelOnSecondCreditStore{Store: mem, cancel: cancel}
	failingServices := service.NewServices(failing, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, completionErr := failingServices.Task.ConfirmComplete(cancelCtx, alice, task.ID)
	cancel()
	if !errors.Is(completionErr, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", completionErr)
	}

	storedTask, _ := mem.GetTask(ctx, task.ID)
	storedPost, _ := mem.GetPost(ctx, post.ID)
	aliceAfter, _ := mem.GetUserByID(ctx, alice.ID)
	bobAfter, _ := mem.GetUserByID(ctx, bob.ID)
	if storedTask.Status != model.TaskPendingConfirm || storedPost.Status != model.PostPendingConfirm || aliceAfter.CreditScore != aliceBefore.CreditScore || bobAfter.CreditScore != bobBefore.CreditScore {
		t.Fatalf("cancel between credits left one-sided credit: task=%s post=%s requester_credit=%d->%d helper_credit=%d->%d error=%v", storedTask.Status, storedPost.Status, aliceBefore.CreditScore, aliceAfter.CreditScore, bobBefore.CreditScore, bobAfter.CreditScore, completionErr)
	}

	// 恢复后重试应能顺利完成，且帮助方只加一次 2 分。
	retry, err := setupServices.Task.ConfirmComplete(ctx, alice, task.ID)
	if err != nil {
		t.Fatalf("retry confirm complete failed: %v", err)
	}
	if retry.Status != model.TaskCompleted {
		t.Fatalf("retry want completed, got %s", retry.Status)
	}
	bobFinal, _ := setupServices.User.GetByID(ctx, bob.ID)
	aliceFinal, _ := setupServices.User.GetByID(ctx, alice.ID)
	if bobFinal.CreditScore != bobBefore.CreditScore+2 {
		t.Fatalf("retry helper credit want %d, got %d", bobBefore.CreditScore+2, bobFinal.CreditScore)
	}
	if aliceFinal.CreditScore != aliceBefore.CreditScore+1 {
		t.Fatalf("retry requester credit want %d, got %d", aliceBefore.CreditScore+1, aliceFinal.CreditScore)
	}
}

func TestMarkCompleteFailureKeepsTaskRetryable(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	alice := mustUser(t, ctx, setupServices, "alice")
	bob := mustUser(t, ctx, setupServices, "bob")
	post, err := setupServices.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "标记完成失败恢复", Content: "帖子状态失败时任务仍应可以重试", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := setupServices.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	if err != nil {
		t.Fatal(err)
	}
	task, err := setupServices.Match.Accept(ctx, alice, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setupServices.Task.ConfirmStart(ctx, alice, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := setupServices.Task.ConfirmStart(ctx, bob, task.ID); err != nil {
		t.Fatal(err)
	}

	failingServices := service.NewServices(&failPostUpdateStore{Store: mem}, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, markErr := failingServices.Task.MarkComplete(ctx, bob, task.ID)
	if !errors.Is(markErr, errPostStatusWrite) {
		t.Fatalf("want post status failure %q, got %v", errPostStatusWrite, markErr)
	}
	storedTask, err := mem.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	storedPost, err := mem.GetPost(ctx, post.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedTask.Status != model.TaskInProgress || storedPost.Status != model.PostInProgress {
		t.Fatalf("failed mark complete left workflow inconsistent: task=%s post=%s error=%v", storedTask.Status, storedPost.Status, markErr)
	}
}

func TestReviewFailureKeepsSubmissionRetryable(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	alice := mustUser(t, ctx, setupServices, "alice")
	bob := mustUser(t, ctx, setupServices, "bob")
	post, _ := setupServices.Post.Create(ctx, alice, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "评价失败恢复", Content: "信用账本失败后评价仍应可以重试", Publish: true,
	})
	app, _ := setupServices.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	task, _ := setupServices.Match.Accept(ctx, alice, app.ID)
	_, _ = setupServices.Task.ConfirmStart(ctx, alice, task.ID)
	_, _ = setupServices.Task.ConfirmStart(ctx, bob, task.ID)
	_, _ = setupServices.Task.MarkComplete(ctx, bob, task.ID)
	_, _ = setupServices.Task.ConfirmComplete(ctx, alice, task.ID)
	bobBefore, _ := mem.GetUserByID(ctx, bob.ID)

	failingServices := service.NewServices(&failReviewCreditStore{Store: mem}, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, submitErr := failingServices.Review.Submit(ctx, alice, task.ID, model.ReviewInput{Score: 5, Tags: []string{"kind"}, Comment: "很热心"})
	if !errors.Is(submitErr, errReviewCreditWrite) {
		t.Fatalf("want review credit failure %q, got %v", errReviewCreditWrite, submitErr)
	}
	storedReview, reviewErr := mem.GetReviewByTaskFrom(ctx, task.ID, alice.ID)
	bobAfter, _ := mem.GetUserByID(ctx, bob.ID)
	if !model.IsNotFound(reviewErr) || bobAfter.CreditScore != bobBefore.CreditScore {
		t.Fatalf("failed review left partial submission: review_id=%s lookup_error=%v recipient_credit=%d->%d operation_error=%v", storedReview.ID, reviewErr, bobBefore.CreditScore, bobAfter.CreditScore, submitErr)
	}
}

func TestAcceptedReportFailureKeepsModerationRetryable(t *testing.T) {
	ctx := context.Background()
	mem := store.NewMemoryStore(time.Now, nil)
	sessions := auth.NewSessionManager(time.Hour)
	setupServices := service.NewServices(mem, auth.NewPasswordHasher(), sessions, nil, 10)
	reporter := mustUser(t, ctx, setupServices, "reporter")
	target := mustUser(t, ctx, setupServices, "target")
	admin, err := mem.CreateUser(ctx, model.User{Username: "admin2", DisplayName: "管理员", Role: model.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	token, err := sessions.Create(target)
	if err != nil {
		t.Fatal(err)
	}
	report, err := setupServices.Report.Create(ctx, reporter, model.ReportInput{TargetType: model.ReportUser, TargetID: target.ID, Reason: "恶意骚扰"})
	if err != nil {
		t.Fatal(err)
	}

	failingServices := service.NewServices(&failReportCreditStore{Store: mem}, auth.NewPasswordHasher(), sessions, nil, 10)
	_, handleErr := failingServices.Report.Handle(ctx, admin, report.ID, model.HandleReportInput{Action: "accept", Freeze: true, Note: "核实成立"})
	if !errors.Is(handleErr, errReportCreditWrite) {
		t.Fatalf("want report credit failure %q, got %v", errReportCreditWrite, handleErr)
	}
	storedReport, _ := mem.GetReport(ctx, report.ID)
	storedTarget, _ := mem.GetUserByID(ctx, target.ID)
	_, sessionErr := sessions.Get(token)
	if storedReport.Status != model.ReportPending || storedTarget.Status != model.UserActive || sessionErr != nil {
		t.Fatalf("failed report handling left partial moderation: report=%s target_status=%s session_error=%v operation_error=%v", storedReport.Status, storedTarget.Status, sessionErr, handleErr)
	}
}

func TestCancelFailureKeepsWorkflowRetryable(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	alice := mustUser(t, ctx, setupServices, "alice")
	bob := mustUser(t, ctx, setupServices, "bob")
	post, _ := setupServices.Post.Create(ctx, alice, model.PostInput{Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal, Title: "取消失败恢复", Content: "帖子写失败后仍应重试", Publish: true})
	app, _ := setupServices.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	task, _ := setupServices.Match.Accept(ctx, alice, app.ID)
	_, _ = setupServices.Task.ConfirmStart(ctx, alice, task.ID)
	_, _ = setupServices.Task.ConfirmStart(ctx, bob, task.ID)

	failingServices := service.NewServices(&failCancelPostStore{Store: mem}, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, cancelErr := failingServices.Task.Cancel(ctx, bob, task.ID, model.CancelInput{Reason: "临时无法继续"})
	if !errors.Is(cancelErr, errCancelPostWrite) {
		t.Fatalf("want cancel post failure %q, got %v", errCancelPostWrite, cancelErr)
	}
	storedTask, _ := mem.GetTask(ctx, task.ID)
	storedPost, _ := mem.GetPost(ctx, post.ID)
	if storedTask.Status != model.TaskInProgress || storedPost.Status != model.PostInProgress {
		t.Fatalf("failed cancellation left split workflow: task=%s post=%s operation_error=%v", storedTask.Status, storedPost.Status, cancelErr)
	}
}

func TestPostCancelFailureKeepsApplicationsAndPostRetryable(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	author := mustUser(t, ctx, setupServices, "cancelauthor")
	applicant := mustUser(t, ctx, setupServices, "cancelapplicant")
	post, err := setupServices.Post.Create(ctx, author, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "帖子取消失败恢复", Content: "报名写失败后应保持可重试", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	application, err := setupServices.Match.Apply(ctx, applicant, post.ID, model.ApplyInput{})
	if err != nil {
		t.Fatal(err)
	}

	failingServices := service.NewServices(&failCancelApplicationStore{Store: mem}, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, cancelErr := failingServices.Post.Cancel(ctx, author, post.ID, "暂时无法提供帮助")
	if !errors.Is(cancelErr, errCancelAppWrite) {
		t.Fatalf("want application cancellation failure %q, got %v", errCancelAppWrite, cancelErr)
	}
	storedPost, _ := mem.GetPost(ctx, post.ID)
	storedApplication, _ := mem.GetApplication(ctx, application.ID)
	if storedPost.Status != model.PostOpen || storedApplication.Status != model.AppPending {
		t.Fatalf("failed post cancellation left partial state: post=%s application=%s operation_error=%v", storedPost.Status, storedApplication.Status, cancelErr)
	}
	if _, err := setupServices.Post.Cancel(ctx, author, post.ID, "暂时无法提供帮助"); err != nil {
		t.Fatalf("retry cancellation should succeed after storage recovers: %v", err)
	}
}

func TestForceCloseInvalidatesPendingApplications(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	author := mustUser(t, ctx, setupServices, "forceauthor")
	applicant := mustUser(t, ctx, setupServices, "forceapplicant")
	admin, err := mem.CreateUser(ctx, model.User{Username: "forceadmin", DisplayName: "管理员", Role: model.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	post, err := setupServices.Post.Create(ctx, author, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "管理员关闭帖子", Content: "关闭后报名不能继续待处理", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	application, err := setupServices.Match.Apply(ctx, applicant, post.ID, model.ApplyInput{})
	if err != nil {
		t.Fatal(err)
	}

	closed, err := setupServices.Post.ForceClose(ctx, admin, post.ID, "内容违规")
	if err != nil {
		t.Fatal(err)
	}
	storedApplication, _ := mem.GetApplication(ctx, application.ID)
	if closed.Status != model.PostClosed || storedApplication.Status == model.AppPending {
		t.Fatalf("force close left an actionable application: post=%s application=%s", closed.Status, storedApplication.Status)
	}
	if _, err := setupServices.Match.Withdraw(ctx, applicant, application.ID); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("application should already be terminal after force close, withdraw error=%v", err)
	}
}

func TestTaskCancelCreditFailureKeepsWorkflowRetryable(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	alice := mustUser(t, ctx, setupServices, "cancelcreditowner")
	bob := mustUser(t, ctx, setupServices, "cancelcredithelper")
	post, _ := setupServices.Post.Create(ctx, alice, model.PostInput{Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal, Title: "取消信用失败", Content: "信用账本失败后应保持可重试", Publish: true})
	app, _ := setupServices.Match.Apply(ctx, bob, post.ID, model.ApplyInput{})
	task, _ := setupServices.Match.Accept(ctx, alice, app.ID)
	_, _ = setupServices.Task.ConfirmStart(ctx, alice, task.ID)
	_, _ = setupServices.Task.ConfirmStart(ctx, bob, task.ID)
	bobBefore, _ := mem.GetUserByID(ctx, bob.ID)

	failingServices := service.NewServices(&failCancelCreditStore{Store: mem}, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, cancelErr := failingServices.Task.Cancel(ctx, bob, task.ID, model.CancelInput{Reason: "临时无法继续"})
	if !errors.Is(cancelErr, errCancelCreditWrite) {
		t.Fatalf("want cancellation credit failure %q, got %v", errCancelCreditWrite, cancelErr)
	}
	storedTask, _ := mem.GetTask(ctx, task.ID)
	storedPost, _ := mem.GetPost(ctx, post.ID)
	bobAfter, _ := mem.GetUserByID(ctx, bob.ID)
	if storedTask.Status != model.TaskInProgress || storedPost.Status != model.PostInProgress || bobAfter.CreditScore != bobBefore.CreditScore {
		t.Fatalf("failed cancellation left partial workflow: task=%s post=%s credit=%d->%d operation_error=%v", storedTask.Status, storedPost.Status, bobBefore.CreditScore, bobAfter.CreditScore, cancelErr)
	}
}

func TestPostCancelSecondApplicationFailureRollsBackAllApplications(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	author := mustUser(t, ctx, setupServices, "multicancelauthor")
	first := mustUser(t, ctx, setupServices, "multicancelfirst")
	second := mustUser(t, ctx, setupServices, "multicancelsecond")
	post, _ := setupServices.Post.Create(ctx, author, model.PostInput{Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal, Title: "多报名取消回滚", Content: "任一报名失败都应整体回滚", Publish: true})
	app1, _ := setupServices.Match.Apply(ctx, first, post.ID, model.ApplyInput{})
	app2, _ := setupServices.Match.Apply(ctx, second, post.ID, model.ApplyInput{})

	failingServices := service.NewServices(&failSecondCancelApplicationStore{Store: mem}, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, cancelErr := failingServices.Post.Cancel(ctx, author, post.ID, "暂时停止")
	if !errors.Is(cancelErr, errSecondCancelAppWrite) {
		t.Fatalf("want second application failure %q, got %v", errSecondCancelAppWrite, cancelErr)
	}
	storedPost, _ := mem.GetPost(ctx, post.ID)
	storedFirst, _ := mem.GetApplication(ctx, app1.ID)
	storedSecond, _ := mem.GetApplication(ctx, app2.ID)
	if storedPost.Status != model.PostOpen || storedFirst.Status != model.AppPending || storedSecond.Status != model.AppPending {
		t.Fatalf("failed batch cancellation left partial state: post=%s first=%s second=%s error=%v", storedPost.Status, storedFirst.Status, storedSecond.Status, cancelErr)
	}
}

func TestReportedPostCreditFailureKeepsModerationRetryable(t *testing.T) {
	ctx, setupServices, mem := setup(t)
	author := mustUser(t, ctx, setupServices, "reportedpostauthor")
	reporter := mustUser(t, ctx, setupServices, "reportedpostreporter")
	admin, _ := mem.CreateUser(ctx, model.User{Username: "reportedpostadmin", DisplayName: "管理员", Role: model.RoleAdmin})
	post, _ := setupServices.Post.Create(ctx, author, model.PostInput{Type: model.PostOffer, Category: model.CategoryOther, Urgency: model.UrgencyNormal, Title: "被举报帖子", Content: "信用失败不应先关闭", Publish: true})
	report, _ := setupServices.Report.Create(ctx, reporter, model.ReportInput{TargetType: model.ReportPost, TargetID: post.ID, Reason: "内容违规"})

	failingServices := service.NewServices(&failReportPostCreditStore{Store: mem}, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, handleErr := failingServices.Report.Handle(ctx, admin, report.ID, model.HandleReportInput{Action: "accept", Note: "核实成立"})
	if !errors.Is(handleErr, errReportPostCreditWrite) {
		t.Fatalf("want reported post credit failure %q, got %v", errReportPostCreditWrite, handleErr)
	}
	storedReport, _ := mem.GetReport(ctx, report.ID)
	storedPost, _ := mem.GetPost(ctx, post.ID)
	if storedReport.Status != model.ReportPending || storedPost.Status != model.PostOpen {
		t.Fatalf("failed post moderation left partial state: report=%s post=%s error=%v", storedReport.Status, storedPost.Status, handleErr)
	}
}
