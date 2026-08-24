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

type cancelBeforeRequesterCreditStore struct {
	store.Store
	cancel context.CancelFunc
	mu     sync.Mutex
	calls  int
}

func (s *cancelBeforeRequesterCreditStore) ApplyCredit(ctx context.Context, userID string, delta int, reason model.CreditReason, relatedID, note string) (model.User, model.CreditLog, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()
	if call == 2 {
		s.cancel()
	}
	return s.Store.ApplyCredit(ctx, userID, delta, reason, relatedID, note)
}

func TestConfirmCompleteCancellationDoesNotLeaveHelperCredit(t *testing.T) {
	setupCtx, setupServices, mem := setup(t)
	requester := mustUser(t, setupCtx, setupServices, "cancel_requester")
	helper := mustUser(t, setupCtx, setupServices, "cancel_helper")
	post, err := setupServices.Post.Create(setupCtx, requester, model.PostInput{
		Type: model.PostRequest, Category: model.CategoryDelivery, Urgency: model.UrgencyNormal,
		Title: "取消请求后的完成补偿", Content: "确认完成被取消时不能留下单边信用", Publish: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := setupServices.Match.Apply(setupCtx, helper, post.ID, model.ApplyInput{})
	if err != nil {
		t.Fatal(err)
	}
	task, err := setupServices.Match.Accept(setupCtx, requester, app.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = setupServices.Task.ConfirmStart(setupCtx, requester, task.ID)
	_, _ = setupServices.Task.ConfirmStart(setupCtx, helper, task.ID)
	_, _ = setupServices.Task.MarkComplete(setupCtx, helper, task.ID)

	requesterBefore, _ := mem.GetUserByID(setupCtx, requester.ID)
	helperBefore, _ := mem.GetUserByID(setupCtx, helper.ID)
	requestCtx, cancel := context.WithCancel(context.Background())
	failing := &cancelBeforeRequesterCreditStore{Store: mem, cancel: cancel}
	failingServices := service.NewServices(failing, auth.NewPasswordHasher(), auth.NewSessionManager(time.Hour), nil, 10)
	_, operationErr := failingServices.Task.ConfirmComplete(requestCtx, requester, task.ID)

	storedTask, _ := mem.GetTask(context.Background(), task.ID)
	storedPost, _ := mem.GetPost(context.Background(), post.ID)
	requesterAfter, _ := mem.GetUserByID(context.Background(), requester.ID)
	helperAfter, _ := mem.GetUserByID(context.Background(), helper.ID)
	if !errors.Is(operationErr, context.Canceled) || storedTask.Status != model.TaskPendingConfirm ||
		storedPost.Status != model.PostPendingConfirm || requesterAfter.CreditScore != requesterBefore.CreditScore ||
		helperAfter.CreditScore != helperBefore.CreditScore {
		t.Fatalf("canceled completion left partial credit: operation_error=%v task=%s post=%s requester_credit=%d->%d helper_credit=%d->%d",
			operationErr, storedTask.Status, storedPost.Status,
			requesterBefore.CreditScore, requesterAfter.CreditScore, helperBefore.CreditScore, helperAfter.CreditScore)
	}
}
