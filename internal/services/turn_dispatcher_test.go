package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vadimgribanov.com/tg-gpt/internal/database"
	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
)

// fakeChatHandler stands in for *TextService so the dispatcher's scheduling, coalescing
// and cancellation can be driven without an LLM client, memory subsystem or Telegram.
type fakeChatHandler struct {
	mu      sync.Mutex
	turns   []fakeTurn
	retries []int64 // command message IDs

	// turnFn, if set, replaces the default "succeed immediately" chat turn.
	turnFn  func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error
	retryFn func(ctx context.Context) error
}

type fakeTurn struct {
	messages []string
	tgMsgIDs []int64
}

func (f *fakeChatHandler) RunQueuedTurn(ctx context.Context, user models.User, mctx TurnContext, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
	turn := fakeTurn{messages: inputTexts(inputs)}
	for _, in := range inputs {
		turn.tgMsgIDs = append(turn.tgMsgIDs, in.TgMessageID)
	}
	f.mu.Lock()
	f.turns = append(f.turns, turn)
	f.mu.Unlock()
	if f.turnFn != nil {
		return f.turnFn(ctx, inputs, drain)
	}
	return nil
}

func (f *fakeChatHandler) Retry(ctx context.Context, user models.User, dialogID, commandMsgID int64) error {
	f.mu.Lock()
	f.retries = append(f.retries, commandMsgID)
	f.mu.Unlock()
	if f.retryFn != nil {
		return f.retryFn(ctx)
	}
	return nil
}

func (f *fakeChatHandler) batches() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, t := range f.turns {
		out = append(out, t.messages)
	}
	return out
}

func (f *fakeChatHandler) turnsSnapshot() []fakeTurn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeTurn(nil), f.turns...)
}

func (f *fakeChatHandler) retryCalls() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.retries...)
}

func inputTexts(inputs []UserInput) []string {
	out := make([]string, len(inputs))
	for i, in := range inputs {
		out[i] = in.Message.Content
	}
	return out
}

// fakeReminderHandler records the reminder occurrences it is asked to fire.
type fakeReminderHandler struct {
	mu       sync.Mutex
	events   []reminderEventPayload
	handleFn func(ctx context.Context, ev reminderEventPayload) error
}

func (f *fakeReminderHandler) HandleReminderEvent(ctx context.Context, user models.User, payload json.RawMessage) error {
	var ev reminderEventPayload
	if err := json.Unmarshal(payload, &ev); err != nil {
		return err
	}
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
	if f.handleFn != nil {
		return f.handleFn(ctx, ev)
	}
	return nil
}

func (f *fakeReminderHandler) handled() []reminderEventPayload {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]reminderEventPayload(nil), f.events...)
}

// timeline records the order in which units of work ran across kinds.
type timeline struct {
	mu    sync.Mutex
	steps []string
}

func (tl *timeline) add(step string) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	tl.steps = append(tl.steps, step)
}

func (tl *timeline) snapshot() []string {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	return append([]string(nil), tl.steps...)
}

type turnDispatcherHarness struct {
	db         *database.DB
	dispatcher *TurnDispatcher
	eventRepo  *repositories.DialogEventRepo
	userRepo   *repositories.UserRepo
	traceRepo  *repositories.TraceRepo
	chat       *fakeChatHandler
	reminders  *fakeReminderHandler
	user       models.User
}

func newTurnDispatcherHarness(t *testing.T) *turnDispatcherHarness {
	t.Helper()
	db, err := database.NewDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}

	eventRepo := repositories.NewDialogEventRepo(db)
	userRepo := repositories.NewUserRepo(db)
	traceRepo := repositories.NewTraceRepo(db)
	chat := &fakeChatHandler{}
	reminders := &fakeReminderHandler{}
	dispatcher := NewTurnDispatcher(db, eventRepo, NewTraceStore(traceRepo), chat, reminders, userRepo)
	t.Cleanup(func() {
		if err := dispatcher.Stop(context.Background()); err != nil {
			t.Logf("stop dispatcher: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Logf("close db: %v", err)
		}
	})

	user, err := userRepo.Register(1001, "Test", "", "test", 5001, true, "test-model")
	if err != nil {
		t.Fatal(err)
	}
	return &turnDispatcherHarness{db: db, dispatcher: dispatcher, eventRepo: eventRepo, userRepo: userRepo, traceRepo: traceRepo, chat: chat, reminders: reminders, user: user}
}

func (h *turnDispatcherHarness) submit(t *testing.T, tgMsgID int64, text string) {
	t.Helper()
	if err := h.dispatcher.Submit(context.Background(), h.user, testDialogID, tgMsgID, llm.Message{Role: llm.RoleUser, Content: text}); err != nil {
		t.Fatal(err)
	}
}

func (h *turnDispatcherHarness) enqueueReminder(t *testing.T, id int64, remindAt time.Time) {
	t.Helper()
	ev := reminderEvent(models.Reminder{ID: id, UserID: h.user.Id, DialogID: testDialogID, RemindAt: remindAt})
	if err := h.dispatcher.Enqueue(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
}

// insert queues an event without waking the dialog, like a row left behind by a
// previous process or one the actor is about to find.
func (h *turnDispatcherHarness) insert(t *testing.T, ev repositories.NewDialogEvent) {
	t.Helper()
	ev.UserID, ev.DialogID = h.user.Id, testDialogID
	if _, err := h.eventRepo.Insert(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
}

func (h *turnDispatcherHarness) pendingCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow(`SELECT count(*) FROM dialog_events WHERE status = 'pending'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (h *turnDispatcherHarness) traceEvents(t *testing.T) []models.TraceEvent {
	t.Helper()
	events, err := h.traceRepo.GetAllForDialog(h.user.Id, testDialogID)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func (h *turnDispatcherHarness) waitIdle(t *testing.T) {
	t.Helper()
	waitUntil(t, 2*time.Second, func() bool { return !h.dispatcher.isActive(h.user.Id, testDialogID) })
}

// testDialogID stands in for a Telegram message thread ID in tests that don't care which
// specific thread is used.
const testDialogID int64 = 777

// waitUntil polls cond until it's true or the timeout elapses, failing the test on
// timeout. Used instead of a fixed sleep since exactly how long the dispatcher takes
// to settle is what these tests are trying not to assume.
func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !cond() {
		t.Fatal("condition not met within timeout")
	}
}

// blockFirstTurn makes the first chat turn wait until release is called (or the turn
// is cancelled), and returns a channel that receives once that turn has started.
func blockFirstTurn(f *fakeChatHandler) (started <-chan struct{}, release func()) {
	startedCh := make(chan struct{}, 1)
	proceed := make(chan struct{})
	var calls int32
	f.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		if atomic.AddInt32(&calls, 1) == 1 {
			startedCh <- struct{}{}
			select {
			case <-proceed:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	var once sync.Once
	return startedCh, func() { once.Do(func() { close(proceed) }) }
}

func waitStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("unit of work never started")
	}
}

func TestTurnDispatcherCoalescesMessagesQueuedWhileATurnIsRunning(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	started, release := blockFirstTurn(h.chat)

	h.submit(t, 1, "first")
	waitStarted(t, started)
	h.submit(t, 2, "second")
	h.submit(t, 3, "third")
	release()
	h.waitIdle(t)

	got := h.chat.batches()
	if fmt.Sprint(got) != "[[first] [second third]]" {
		t.Fatalf("expected [[first] [second third]], got %v", got)
	}
	if turns := h.chat.turnsSnapshot(); turns[1].tgMsgIDs[1] != 3 {
		t.Fatalf("expected each input to carry its Telegram message ID, got %#v", turns[1].tgMsgIDs)
	}
}

func TestTurnDispatcherFoldsMessagesIntoARunningTurnViaDrain(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	submitted := make(chan struct{})
	var drained []string
	h.chat.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		if inputs[0].Message.Content != "first" {
			return nil
		}
		<-submitted
		more, err := drain(ctx)
		drained = inputTexts(more)
		return err
	}

	h.submit(t, 1, "first")
	waitUntil(t, 2*time.Second, func() bool { return len(h.chat.batches()) == 1 })
	h.submit(t, 2, "second")
	close(submitted)
	h.waitIdle(t)

	if fmt.Sprint(drained) != "[second]" {
		t.Fatalf("expected the running turn to drain [second], got %v", drained)
	}
	if got := h.chat.batches(); len(got) != 1 {
		t.Fatalf("expected the drained message not to start a second turn, got %v", got)
	}
}

func TestTurnDispatcherRunsDifferentDialogsConcurrently(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	user2, err := h.userRepo.Register(1002, "Test2", "", "test2", 5002, true, "test-model")
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	h.chat.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		started <- struct{}{}
		<-release
		return nil
	}

	h.submit(t, 1, "a")
	if err := h.dispatcher.Submit(context.Background(), user2, testDialogID, 1, llm.Message{Role: llm.RoleUser, Content: "b"}); err != nil {
		t.Fatal(err)
	}

	// If different dialogs were serialized, the second turn would never start while the
	// first is blocked on <-release, and this would time out.
	for i := 0; i < 2; i++ {
		waitStarted(t, started)
	}
	close(release)
	waitUntil(t, 2*time.Second, func() bool {
		return !h.dispatcher.isActive(h.user.Id, testDialogID) && !h.dispatcher.isActive(user2.Id, testDialogID)
	})
}

func TestTurnDispatcherRunsUnitsInQueueOrderWithoutMixingKinds(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	var tl timeline
	started, release := blockFirstTurn(h.chat)
	inner := h.chat.turnFn
	h.chat.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		tl.add(fmt.Sprintf("chat:%v", inputTexts(inputs)))
		return inner(ctx, inputs, drain)
	}
	h.chat.retryFn = func(ctx context.Context) error {
		tl.add("retry")
		return nil
	}
	h.reminders.handleFn = func(ctx context.Context, ev reminderEventPayload) error {
		tl.add(fmt.Sprintf("reminder:%d", ev.ReminderID))
		return nil
	}

	h.submit(t, 1, "first")
	waitStarted(t, started)
	h.submit(t, 2, "second")
	// Queued directly: EnqueueRetry refuses while the dialog is busy.
	h.insert(t, repositories.NewDialogEvent{Kind: repositories.DialogEventKindRetry, Payload: struct{}{}, TgMessageID: 50})
	h.submit(t, 3, "third")
	h.enqueueReminder(t, 42, time.Unix(1_700_000_000, 0))
	h.submit(t, 4, "fourth")
	release()
	h.waitIdle(t)

	// "third" was sent after the retry, so it must not be answered before it: the retry
	// would then regenerate the wrong exchange.
	want := "[chat:[first] chat:[second] retry chat:[third] reminder:42 chat:[fourth]]"
	if got := fmt.Sprint(tl.snapshot()); got != want {
		t.Fatalf("expected %s, got %s", want, got)
	}
}

func TestTurnDispatcherDrainStopsAtAQueuedRetry(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	queued := make(chan struct{})
	var drained []string
	h.chat.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		if inputs[0].Message.Content != "first" {
			return nil
		}
		<-queued
		more, err := drain(ctx)
		drained = inputTexts(more)
		return err
	}

	h.submit(t, 1, "first")
	waitUntil(t, 2*time.Second, func() bool { return len(h.chat.batches()) == 1 })
	h.submit(t, 2, "before retry")
	h.insert(t, repositories.NewDialogEvent{Kind: repositories.DialogEventKindRetry, Payload: struct{}{}, TgMessageID: 50})
	h.submit(t, 3, "after retry")
	close(queued)
	h.waitIdle(t)

	if fmt.Sprint(drained) != "[before retry]" {
		t.Fatalf("expected only the message before the retry drained, got %v", drained)
	}
	if got := h.chat.batches(); fmt.Sprint(got) != "[[first] [after retry]]" {
		t.Fatalf("expected the message after the retry to run after it, got %v", got)
	}
}

func TestTurnDispatcherDuplicateEnqueueWakesAnIdleDialog(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	// A message left pending with no actor running (e.g. the actor exited on a
	// database error).
	h.insert(t, repositories.NewDialogEvent{Kind: repositories.DialogEventKindMessage, Payload: llm.Message{Role: llm.RoleUser, Content: "left behind"}, TgMessageID: 1})

	// Telegram redelivers the same update: not stored again, but the dialog wakes up.
	h.submit(t, 1, "left behind")
	h.waitIdle(t)
	if got := h.chat.batches(); fmt.Sprint(got) != "[[left behind]]" {
		t.Fatalf("expected the pending message answered once, got %v", got)
	}
}

func TestTurnDispatcherDoesNotAnswerARedeliveredMessageTwice(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	h.submit(t, 1, "hello")
	h.waitIdle(t)
	h.submit(t, 1, "hello") // Telegram delivered the same update again
	h.waitIdle(t)

	if got := h.chat.batches(); len(got) != 1 {
		t.Fatalf("expected the redelivered message ignored, got %v", got)
	}
}

func TestTurnDispatcherDiscardsAnUnreadableMessageAndKeepsGoing(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	h.insert(t, repositories.NewDialogEvent{Kind: repositories.DialogEventKindMessage, Payload: "not a message object", TgMessageID: 1})
	h.enqueueReminder(t, 3, time.Unix(1_700_000_000, 0))
	h.waitIdle(t)

	if got := h.chat.batches(); len(got) != 0 {
		t.Fatalf("expected no turn for the unreadable message, got %v", got)
	}
	if ev := h.reminders.handled(); len(ev) != 1 {
		t.Fatalf("expected the reminder behind it to run, got %#v", ev)
	}
}

func TestTurnDispatcherCancelStopsTheTurnDiscardsQueuedChatKeepsReminders(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	started := make(chan struct{}, 1)
	var once sync.Once
	h.chat.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		once.Do(func() { started <- struct{}{} })
		<-ctx.Done()
		return ctx.Err()
	}

	h.submit(t, 1, "first")
	waitStarted(t, started)
	h.submit(t, 2, "second")
	h.insert(t, repositories.NewDialogEvent{Kind: repositories.DialogEventKindRetry, Payload: struct{}{}, TgMessageID: 3})
	h.enqueueReminder(t, 9, time.Unix(1_700_000_000, 0))

	if err := h.dispatcher.CancelDialog(context.Background(), h.user.Id, testDialogID); err != nil {
		t.Fatal(err)
	}
	h.waitIdle(t)

	if got := h.chat.batches(); fmt.Sprint(got) != "[[first]]" {
		t.Fatalf("expected the queued message discarded, got turns %v", got)
	}
	if got := h.chat.retryCalls(); len(got) != 0 {
		t.Fatalf("expected the queued retry discarded, got %v", got)
	}
	if ev := h.reminders.handled(); len(ev) != 1 || ev[0].ReminderID != 9 {
		t.Fatalf("expected the queued reminder to survive /cancel and run, got %#v", ev)
	}
	assertInterruptedTurn(t, h.traceEvents(t), "first")
}

// assertInterruptedTurn checks that a cancelled turn stays in history: the user's
// message, then the interruption marker as its answer.
func assertInterruptedTurn(t *testing.T, events []models.TraceEvent, userText string) {
	t.Helper()
	if len(events) != 2 || events[0].EventType != models.EventTypeUserMsg || events[1].EventType != models.EventTypeModelMsg {
		t.Fatalf("expected the user's message and an interruption marker, got %d events", len(events))
	}
	var user models.UserMsgPayload
	var model models.ModelMsgPayload
	if err := json.Unmarshal(events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(events[1].Payload, &model); err != nil {
		t.Fatal(err)
	}
	if user.Content != userText || model.Content != interruptedNote {
		t.Fatalf("expected %q answered by the interruption marker, got %q / %q", userText, user.Content, model.Content)
	}
}

func TestTurnDispatcherCancelWhileTakingAUnitDropsItAndMarksIt(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	key := conversationKey{userID: h.user.Id, dialogID: testDialogID}
	h.insert(t, repositories.NewDialogEvent{Kind: repositories.DialogEventKindMessage, Payload: llm.Message{Role: llm.RoleUser, Content: "taken"}, TgMessageID: 1})

	// The worker created the unit's context and took the batch out of the queue; /cancel
	// arrives before the unit starts, after its discard can no longer reach the batch.
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	s := &dialogState{cancel: cancel}
	h.dispatcher.mu.Lock()
	h.dispatcher.active[key] = s
	h.dispatcher.mu.Unlock()
	work, err := h.dispatcher.next(context.Background(), key)
	if err != nil || work == nil {
		t.Fatalf("expected a unit, got %v %v", work, err)
	}
	if err := h.dispatcher.CancelDialog(context.Background(), h.user.Id, testDialogID); err != nil {
		t.Fatal(err)
	}
	h.dispatcher.handle(ctx, key, s, h.user, work)

	if got := h.chat.batches(); len(got) != 0 {
		t.Fatalf("expected the cancelled unit not to run, got %v", got)
	}
	assertInterruptedTurn(t, h.traceEvents(t), "taken")
}

func TestTurnDispatcherCancelWhileTakingAReminderStillRunsIt(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	key := conversationKey{userID: h.user.Id, dialogID: testDialogID}
	h.insert(t, reminderEvent(models.Reminder{ID: 5, RemindAt: time.Unix(100, 0)}))

	ctx, cancel := context.WithCancelCause(context.Background())
	s := &dialogState{cancel: cancel}
	work, err := h.dispatcher.next(context.Background(), key)
	if err != nil || work == nil {
		t.Fatalf("expected a unit, got %v %v", work, err)
	}
	cancel(errUserCancelled)
	h.dispatcher.handle(ctx, key, s, h.user, work)

	if ev := h.reminders.handled(); len(ev) != 1 {
		t.Fatalf("expected the reminder to run despite /cancel, got %#v", ev)
	}
}

func TestTurnDispatcherEnqueueDuringStopIsSafe(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	// Updates keep arriving while the process shuts down: starting a worker must never
	// race Stop's wait (wg.Add during wg.Wait), and late events stay queued.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 50; i++ {
			h.submit(t, int64(i), fmt.Sprint(i))
		}
	}()
	if err := h.dispatcher.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	answered := 0
	for _, b := range h.chat.batches() {
		answered += len(b)
	}
	if answered+h.pendingCount(t) != 50 {
		t.Fatalf("expected every message answered or kept queued, got %d answered and %d pending", answered, h.pendingCount(t))
	}
}

func TestTurnDispatcherCancelAfterTheAnswerWasSavedDoesNotMarkItInterrupted(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	saved := make(chan struct{})
	h.chat.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		// The final answer is saved; /cancel arrives while it is still being delivered.
		mctx := TurnContext{UserID: h.user.Id, DialogID: testDialogID, UserTraceID: inputs[0].TraceID}
		if _, err := NewTraceStore(h.traceRepo).AppendModelMsg(mctx, "the full answer", nil, "m", 0); err != nil {
			return err
		}
		close(saved)
		<-ctx.Done()
		return ctx.Err()
	}

	h.submit(t, 1, "question")
	<-saved
	if err := h.dispatcher.CancelDialog(context.Background(), h.user.Id, testDialogID); err != nil {
		t.Fatal(err)
	}
	h.waitIdle(t)

	events := h.traceEvents(t)
	if len(events) != 2 {
		t.Fatalf("expected the question and its answer only, got %d events", len(events))
	}
	var answer models.ModelMsgPayload
	if err := json.Unmarshal(events[1].Payload, &answer); err != nil {
		t.Fatal(err)
	}
	if answer.Content != "the full answer" {
		t.Fatalf("expected no interruption note after a saved answer, got %q", answer.Content)
	}
}

func TestTurnDispatcherCancelLeavesARunningReminderAlone(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var cancelled atomic.Bool
	h.reminders.handleFn = func(ctx context.Context, ev reminderEventPayload) error {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			cancelled.Store(true)
		}
		return nil
	}

	h.enqueueReminder(t, 4, time.Unix(1_700_000_000, 0))
	waitStarted(t, started)
	if err := h.dispatcher.CancelDialog(context.Background(), h.user.Id, testDialogID); err != nil {
		t.Fatal(err)
	}
	close(release)
	h.waitIdle(t)

	if cancelled.Load() {
		t.Fatal("expected /cancel to leave a running reminder alone (it would only fire again)")
	}
}

func TestTurnDispatcherCancelWhileIdleDoesNotDropLaterMessages(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	h.submit(t, 1, "before")
	h.waitIdle(t)

	if err := h.dispatcher.CancelDialog(context.Background(), h.user.Id, testDialogID); err != nil {
		t.Fatal(err)
	}
	h.submit(t, 2, "after")
	h.waitIdle(t)

	if got := h.chat.batches(); fmt.Sprint(got) != "[[before] [after]]" {
		t.Fatalf("expected the message after /cancel answered, got %v", got)
	}
}

func TestTurnDispatcherKeepsProcessingAfterAFailedTurn(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	started, release := blockFirstTurn(h.chat)
	inner := h.chat.turnFn
	h.chat.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		if err := inner(ctx, inputs, drain); err != nil {
			return err
		}
		if inputs[0].Message.Content == "boom" {
			return errors.New("provider error")
		}
		return nil
	}

	h.submit(t, 1, "boom")
	waitStarted(t, started)
	h.submit(t, 2, "after")
	release()
	h.waitIdle(t)

	if got := h.chat.batches(); fmt.Sprint(got) != "[[boom] [after]]" {
		t.Fatalf("expected the queue to keep going after a failed turn, got %v", got)
	}
}

func TestTurnDispatcherRefusesRetryWhileBusy(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	started, release := blockFirstTurn(h.chat)

	h.submit(t, 1, "question")
	waitStarted(t, started)
	if err := h.dispatcher.EnqueueRetry(context.Background(), h.user, testDialogID, 2); !errors.Is(err, ErrDialogBusy) {
		t.Fatalf("expected /retry refused while the answer is being generated, got %v", err)
	}
	release()
	h.waitIdle(t)

	if err := h.dispatcher.EnqueueRetry(context.Background(), h.user, testDialogID, 3); err != nil {
		t.Fatal(err)
	}
	h.waitIdle(t)
	if got := h.chat.retryCalls(); fmt.Sprint(got) != "[3]" {
		t.Fatalf("expected the retry sent once idle to run, replying to its command, got %v", got)
	}
}

func TestTurnDispatcherStartResumesQueuedDialogsAndDropsStaleOnes(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	h.insert(t, repositories.NewDialogEvent{Kind: repositories.DialogEventKindMessage, Payload: llm.Message{Role: llm.RoleUser, Content: "stale"}, TgMessageID: 1})
	h.insert(t, repositories.NewDialogEvent{Kind: repositories.DialogEventKindRetry, Payload: struct{}{}, TgMessageID: 4})
	h.insert(t, repositories.NewDialogEvent{Kind: repositories.DialogEventKindMessage, Payload: llm.Message{Role: llm.RoleUser, Content: "fresh"}, TgMessageID: 2})
	h.insert(t, reminderEvent(models.Reminder{ID: 3, RemindAt: time.Unix(100, 0)}))
	staleAt := time.Now().Add(-staleEventAge - time.Hour).Unix()
	if _, err := h.db.Exec(`UPDATE dialog_events SET created_at = ? WHERE tg_message_id IN (1, 4) OR kind = 'reminder'`, staleAt); err != nil {
		t.Fatal(err)
	}

	if err := h.dispatcher.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.waitIdle(t)

	turns := h.chat.turnsSnapshot()
	// The resumed turn knows which message to reply to, so the answer reaches Telegram
	// even though the process that received it is gone.
	if len(turns) != 1 || turns[0].messages[0] != "fresh" || turns[0].tgMsgIDs[0] != 2 {
		t.Fatalf("expected only the fresh message answered, replying to message 2, got %#v", turns)
	}
	if got := h.chat.retryCalls(); len(got) != 0 {
		t.Fatalf("expected the stale retry discarded, got %v", got)
	}
	// Reminders are kept however old: they are still claimed and must fire or release.
	if ev := h.reminders.handled(); len(ev) != 1 || ev[0].ReminderID != 3 {
		t.Fatalf("expected the queued reminder resumed, got %#v", ev)
	}
}

func TestTurnDispatcherAnswersAMessageQueuedBeforeTheUpgrade(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	// A message the old queue held when the new version was deployed.
	for _, stmt := range []string{
		`CREATE TABLE pending_user_inputs (
			id INTEGER PRIMARY KEY AUTOINCREMENT, user_id INTEGER NOT NULL, dialog_id INTEGER NOT NULL,
			tg_message_id INTEGER NOT NULL, payload TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending',
			attached_trace_id INTEGER, created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
			updated_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')))`,
		fmt.Sprintf(`INSERT INTO pending_user_inputs (user_id, dialog_id, tg_message_id, payload)
			VALUES (%d, %d, 55, '{"role":"user","content":"queued before the upgrade"}')`, h.user.Id, testDialogID),
	} {
		if _, err := h.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.db.Migrate(); err != nil {
		t.Fatal(err)
	}

	if err := h.dispatcher.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.waitIdle(t)

	turns := h.chat.turnsSnapshot()
	if len(turns) != 1 || turns[0].messages[0] != "queued before the upgrade" || turns[0].tgMsgIDs[0] != 55 {
		t.Fatalf("expected the migrated message answered, got %#v", turns)
	}
}

func TestTurnDispatcherStopLetsTheRunningTurnFinish(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	started, release := blockFirstTurn(h.chat)
	var cancelled atomic.Bool
	inner := h.chat.turnFn
	h.chat.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		err := inner(ctx, inputs, drain)
		if ctx.Err() != nil {
			cancelled.Store(true)
		}
		return err
	}

	h.submit(t, 1, "in flight")
	waitStarted(t, started)
	h.submit(t, 2, "queued")

	stopped := make(chan error, 1)
	go func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		stopped <- h.dispatcher.Stop(stopCtx)
	}()
	time.Sleep(20 * time.Millisecond)
	release()
	if err := <-stopped; err != nil {
		t.Fatalf("expected Stop to wait for the turn and return cleanly, got %v", err)
	}

	if cancelled.Load() {
		t.Fatal("expected the in-flight turn to finish, not be cancelled")
	}
	if got := h.chat.batches(); len(got) != 1 {
		t.Fatalf("expected no new unit started during shutdown, got %v", got)
	}
	if n := h.pendingCount(t); n != 1 {
		t.Fatalf("expected the queued message kept for the next start, got %d pending", n)
	}
	// A handler still running during shutdown (e.g. a slow voice transcription) saves
	// its message for the next start instead of losing it.
	h.submit(t, 3, "late")
	if n := h.pendingCount(t); n != 2 {
		t.Fatalf("expected the late message kept for the next start, got %d pending", n)
	}
	if got := h.chat.batches(); len(got) != 1 {
		t.Fatalf("expected nothing to run after Stop, got %v", got)
	}
}

func TestTurnDispatcherStopCancelsWorkThatOutlivesTheTimeout(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	started := make(chan struct{}, 1)
	h.chat.turnFn = func(ctx context.Context, inputs []UserInput, drain func(context.Context) ([]UserInput, error)) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}

	h.submit(t, 1, "long")
	waitStarted(t, started)

	stopCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := h.dispatcher.Stop(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected Stop to cancel the turn after its timeout, got %v", err)
	}
}

func TestTurnDispatcherAnswersEveryMessageWhenEnqueueRacesActorExit(t *testing.T) {
	h := newTurnDispatcherHarness(t)
	// Each Submit can land while the previous actor is deciding to exit; every message
	// must still be answered (the lost-wakeup case).
	const n = 200
	for i := 1; i <= n; i++ {
		h.submit(t, int64(i), fmt.Sprint(i))
	}
	waitUntil(t, 5*time.Second, func() bool {
		total := 0
		for _, b := range h.chat.batches() {
			total += len(b)
		}
		return total == n
	})
}
