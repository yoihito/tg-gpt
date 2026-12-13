package services

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"
	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
)

// fakeTelegramServer records every sendMessage call a *tele.Bot makes against it and
// answers with the minimum valid Telegram API response the client library needs.
type fakeTelegramServer struct {
	mu        sync.Mutex
	messages  []string
	threadIDs []string
	replyTos  []string
	server    *httptest.Server
}

func newFakeTelegramServer(t *testing.T) *fakeTelegramServer {
	t.Helper()
	f := &fakeTelegramServer{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			var body struct {
				Text     string `json:"text"`
				ThreadID string `json:"message_thread_id"`
				ReplyTo  string `json:"reply_to_message_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.messages = append(f.messages, body.Text)
			f.threadIDs = append(f.threadIDs, body.ThreadID)
			f.replyTos = append(f.replyTos, body.ReplyTo)
			f.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1,"date":0,"chat":{"id":1,"type":"private"}}}`))
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeTelegramServer) sentMessages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.messages...)
}

func (f *fakeTelegramServer) sentThreadIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.threadIDs...)
}

func (f *fakeTelegramServer) sentReplyTos() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.replyTos...)
}

func newTestBot(t *testing.T, url string) *tele.Bot {
	t.Helper()
	bot, err := tele.NewBot(tele.Settings{Token: "test-token", URL: url, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	return bot
}

// syncFiringQueue fires each queued reminder immediately, standing in for the dialog
// actor so these tests exercise claim → fire → reschedule end to end. Queueing order
// and per-dialog serialization are covered by the TurnDispatcher tests.
type syncFiringQueue struct {
	firer *ReminderFirer
	users *repositories.UserRepo
}

func (q syncFiringQueue) Enqueue(ctx context.Context, ev repositories.NewDialogEvent) error {
	payload, err := json.Marshal(ev.Payload)
	if err != nil {
		return err
	}
	user, err := q.users.GetUser(ev.UserID)
	if err != nil {
		return err
	}
	return q.firer.HandleReminderEvent(ctx, user, payload)
}

// newSyncReminders builds a scheduler whose claimed reminders fire synchronously.
func newSyncReminders(repos reminderTestRepos, bot *tele.Bot, runner ScheduledActionRunner) (*ReminderScheduler, *ReminderFirer) {
	firer := NewReminderFirer(repos.reminderRepo, repos.userRepo, repos.prefRepo, NewTraceStore(repos.traceRepo), bot, runner)
	return NewReminderScheduler(repos.reminderRepo, syncFiringQueue{firer: firer, users: repos.userRepo}), firer
}

type scheduledRunnerFunc func(context.Context, models.User, models.Reminder) (bool, string, error)

func (f scheduledRunnerFunc) RunScheduledAction(ctx context.Context, user models.User, reminder models.Reminder) (ScheduledActionResult, error) {
	notified, message, err := f(ctx, user, reminder)
	return ScheduledActionResult{Notified: notified, Message: message}, err
}

func TestReminderSchedulerFiresDueOneShotReminder(t *testing.T) {
	repos := newReminderTestRepos(t)
	fakeTg := newFakeTelegramServer(t)
	scheduler, _ := newSyncReminders(repos, newTestBot(t, fakeTg.server.URL), nil)

	id, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, Message: "buy milk",
		RemindAt: time.Now().Add(-time.Minute), RecurrenceInterval: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	sent := fakeTg.sentMessages()
	if len(sent) != 1 || !strings.Contains(sent[0], "buy milk") {
		t.Fatalf("expected one message mentioning the reminder, got %#v", sent)
	}
	fired, err := repos.reminderRepo.GetReminderByID(id, reminderTestUserID)
	if err != nil {
		t.Fatal(err)
	}
	if !fired.IsFired {
		t.Fatal("expected reminder to be marked fired")
	}
	if fired.IsProcessing {
		t.Fatal("expected claim to be released once fired")
	}
}

func TestReminderSchedulerRoutesNotifyReminderToOriginThread(t *testing.T) {
	repos := newReminderTestRepos(t)
	fakeTg := newFakeTelegramServer(t)
	scheduler, _ := newSyncReminders(repos, newTestBot(t, fakeTg.server.URL), nil)

	const originDialogID = int64(555)
	if _, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, DialogID: originDialogID, Message: "water the plants",
		RemindAt: time.Now().Add(-time.Minute), RecurrenceInterval: 1,
	}); err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	threads := fakeTg.sentThreadIDs()
	if len(threads) != 1 || threads[0] != "555" {
		t.Fatalf("expected the reminder routed to its origin thread (555), got %v", threads)
	}
	events, err := repos.traceRepo.GetAllForDialog(reminderTestUserID, originDialogID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 {
		t.Fatal("expected the reminder fire to be recorded in the origin thread's trace")
	}
}

func TestReminderSchedulerSkipsReminderNotYetDue(t *testing.T) {
	repos := newReminderTestRepos(t)
	fakeTg := newFakeTelegramServer(t)
	scheduler, _ := newSyncReminders(repos, newTestBot(t, fakeTg.server.URL), nil)

	if _, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, Message: "future reminder",
		RemindAt: time.Now().Add(time.Hour), RecurrenceInterval: 1,
	}); err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	if sent := fakeTg.sentMessages(); len(sent) != 0 {
		t.Fatalf("expected no messages sent for a not-yet-due reminder, got %#v", sent)
	}
}

func TestReminderSchedulerReschedulesRecurringReminderAfterFiring(t *testing.T) {
	repos := newReminderTestRepos(t)
	fakeTg := newFakeTelegramServer(t)
	scheduler, _ := newSyncReminders(repos, newTestBot(t, fakeTg.server.URL), nil)

	if err := repos.prefRepo.Upsert(repositories.UpsertPreferenceInput{
		UserID: reminderTestUserID, Key: "timezone", Value: "UTC", Source: "explicit",
	}); err != nil {
		t.Fatal(err)
	}

	daily := models.RecurrenceTypeDaily
	firstRun := time.Now().Add(-time.Minute)
	id, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, Message: "daily standup",
		RemindAt: firstRun, IsRecurring: true,
		RecurrenceType: &daily, RecurrenceInterval: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	rescheduled, err := repos.reminderRepo.GetReminderByID(id, reminderTestUserID)
	if err != nil {
		t.Fatal(err)
	}
	if rescheduled.IsFired {
		t.Fatal("recurring reminder should not be marked fired — it was rescheduled instead")
	}
	// Stored and reloaded at second precision, so compare at that precision too.
	wantNext := firstRun.AddDate(0, 0, 1).Unix()
	if rescheduled.RemindAt.Unix() != wantNext {
		t.Fatalf("remind_at: got %v want unix %d (one day after the previous occurrence)", rescheduled.RemindAt, wantNext)
	}
	if sent := fakeTg.sentMessages(); len(sent) != 1 || !strings.Contains(sent[0], "daily standup") {
		t.Fatalf("expected the recurring reminder to still fire once before rescheduling, got %#v", sent)
	}
}

// TestNextFutureOccurrenceFastForwardsThroughDrift is the regression test for a
// recurring reminder that fell far behind (e.g. an hourly check whose base RemindAt was
// hours in the past): CalculateNextOccurrence only ever advances one interval, so
// without fast-forwarding, rescheduleRecurring would persist a next_time that's still
// due immediately, and the scheduler's 30s poll would re-fire it over and over (running
// the full scheduled action, LLM calls included) until enough ticks had passed to catch
// up one hour at a time — "every hour" effectively becoming "every 30 seconds" for
// however long the drift was.
func TestNextFutureOccurrenceFastForwardsThroughDrift(t *testing.T) {
	hourly := models.RecurrenceTypeHourly
	now := time.Now()
	reminder := models.Reminder{
		RemindAt:           now.Add(-5*time.Hour - 10*time.Minute), // drifted ~5h behind
		IsRecurring:        true,
		RecurrenceType:     &hourly,
		RecurrenceInterval: 1,
	}

	next := nextFutureOccurrence(reminder, time.UTC, now)
	if next == nil {
		t.Fatal("expected a next occurrence")
	}
	if !next.After(now) {
		t.Fatalf("expected the fast-forwarded occurrence to be in the future, got %v (now=%v)", next, now)
	}
	// It should land on the *next* hourly slot after now, not jump arbitrarily far
	// ahead: at most one interval beyond now.
	if next.Sub(now) > time.Hour {
		t.Fatalf("expected the next occurrence within one hour of now, got %v ahead", next.Sub(now))
	}
}

func TestReminderSchedulerFiresOnceForHourlyReminderThatDriftedFarBehind(t *testing.T) {
	repos := newReminderTestRepos(t)
	fakeTg := newFakeTelegramServer(t)
	scheduler, _ := newSyncReminders(repos, newTestBot(t, fakeTg.server.URL), nil)

	if err := repos.prefRepo.Upsert(repositories.UpsertPreferenceInput{
		UserID: reminderTestUserID, Key: "timezone", Value: "UTC", Source: "explicit",
	}); err != nil {
		t.Fatal(err)
	}

	hourly := models.RecurrenceTypeHourly
	id, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, Message: "hourly check",
		RemindAt: time.Now().Add(-5 * time.Hour), IsRecurring: true,
		RecurrenceType: &hourly, RecurrenceInterval: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	if sent := fakeTg.sentMessages(); len(sent) != 1 {
		t.Fatalf("expected exactly one fire despite 5h of drift, got %d: %#v", len(sent), sent)
	}
	rescheduled, err := repos.reminderRepo.GetReminderByID(id, reminderTestUserID)
	if err != nil {
		t.Fatal(err)
	}
	if !rescheduled.RemindAt.After(time.Now()) {
		t.Fatalf("expected the rescheduled time to be in the future, got %v", rescheduled.RemindAt)
	}

	// Claiming again immediately must be a no-op: the schedule has already caught up.
	scheduler.claimDueReminders(context.Background())
	if sent := fakeTg.sentMessages(); len(sent) != 1 {
		t.Fatalf("expected no additional fire right after catching up, got %d: %#v", len(sent), sent)
	}
}

func TestReminderSchedulerDoesNotDoubleFireAConcurrentlyClaimedReminder(t *testing.T) {
	repos := newReminderTestRepos(t)
	fakeTg := newFakeTelegramServer(t)
	scheduler, _ := newSyncReminders(repos, newTestBot(t, fakeTg.server.URL), nil)

	id, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, Message: "shared reminder",
		RemindAt: time.Now().Add(-time.Minute), RecurrenceInterval: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Another tick already holds a fresh claim on this reminder — this one must see
	// it's unclaimable and skip it instead of firing a duplicate notification.
	if claimed, err := repos.reminderRepo.ClaimReminder(id, time.Now()); err != nil || !claimed {
		t.Fatalf("expected the direct claim to succeed, claimed=%v err=%v", claimed, err)
	}

	scheduler.claimDueReminders(context.Background())

	if sent := fakeTg.sentMessages(); len(sent) != 0 {
		t.Fatalf("expected no message sent for an already-claimed reminder, got %#v", sent)
	}
}

func TestFireScheduledActionSkipsSendWhenAgentHasNothingToReport(t *testing.T) {
	repos := newReminderTestRepos(t)
	fakeTg := newFakeTelegramServer(t)
	scheduler, _ := newSyncReminders(repos, newTestBot(t, fakeTg.server.URL), scheduledRunnerFunc(func(context.Context, models.User, models.Reminder) (bool, string, error) {
		return false, "", nil
	}))
	id, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, Message: "check news", ActionType: models.ReminderActionPrompt, ActionPrompt: "check",
		RemindAt: time.Now().Add(-time.Minute), RecurrenceInterval: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	if sent := fakeTg.sentMessages(); len(sent) != 0 {
		t.Fatalf("expected no message when the agent found nothing to report, got %#v", sent)
	}
	fired, err := repos.reminderRepo.GetReminderByID(id, reminderTestUserID)
	if err != nil {
		t.Fatal(err)
	}
	if !fired.IsFired || fired.IsProcessing {
		t.Fatal("a silent check should still be marked fired, same as a notified one")
	}
}

func TestFireScheduledActionSendsToOriginThreadWhenNotified(t *testing.T) {
	repos := newReminderTestRepos(t)
	fakeTg := newFakeTelegramServer(t)
	scheduler, _ := newSyncReminders(repos, newTestBot(t, fakeTg.server.URL), scheduledRunnerFunc(func(context.Context, models.User, models.Reminder) (bool, string, error) {
		return true, "breaking news!", nil
	}))
	if _, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, DialogID: 42, Message: "check news",
		ActionType: models.ReminderActionPrompt, ActionPrompt: "check",
		RemindAt: time.Now().Add(-time.Minute), RecurrenceInterval: 1,
	}); err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	sent := fakeTg.sentMessages()
	if len(sent) != 1 || sent[0] != "breaking news!" {
		t.Fatalf("expected the notify_user message to be sent, got %#v", sent)
	}
	threads := fakeTg.sentThreadIDs()
	if len(threads) != 1 || threads[0] != "42" {
		t.Fatalf("expected the message routed to its origin thread (42), got %v", threads)
	}
}

func TestScheduledDeliveryTimeoutReleasesClaim(t *testing.T) {
	repos := newReminderTestRepos(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 230","parameters":{"retry_after":230}}`))
	}))
	defer server.Close()
	scheduler, firer := newSyncReminders(repos, newTestBot(t, server.URL), scheduledRunnerFunc(func(context.Context, models.User, models.Reminder) (bool, string, error) {
		return true, "scheduled answer", nil
	}))
	firer.deliveryTimeout = 20 * time.Millisecond
	id, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, Message: "action", ActionType: models.ReminderActionPrompt,
		RemindAt: time.Now().Add(-time.Minute), RecurrenceInterval: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() { scheduler.claimDueReminders(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("delivery timeout did not bound retries")
	}
	reminder, err := repos.reminderRepo.GetReminderByID(id, reminderTestUserID)
	if err != nil {
		t.Fatal(err)
	}
	if reminder.IsProcessing || reminder.IsFired {
		t.Fatal("timed-out delivery should remain eligible for retry")
	}
}

// turnReturningRunner reports a notified run whose turn is already in the trace, like
// TextService.RunScheduledAction.
type turnReturningRunner struct{ trace *TraceStore }

func (r turnReturningRunner) RunScheduledAction(ctx context.Context, user models.User, reminder models.Reminder) (ScheduledActionResult, error) {
	mctx, err := r.trace.BeginTurn(user.Id, reminder.DialogID, llm.Message{Role: llm.RoleUser, Content: "[Scheduled reminder action triggered]"}, 0)
	if err != nil {
		return ScheduledActionResult{}, err
	}
	if _, err := r.trace.AppendModelMsg(mctx, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: "c1", Name: "notify_user", Arguments: `{"message":"scheduled answer"}`}}}, "m", 0); err != nil {
		return ScheduledActionResult{}, err
	}
	return ScheduledActionResult{Notified: true, Message: "scheduled answer", Turn: mctx}, nil
}

func TestFailedScheduledDeliveryDiscardsTheRun(t *testing.T) {
	repos := newReminderTestRepos(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`))
	}))
	defer server.Close()
	scheduler, _ := newSyncReminders(repos, newTestBot(t, server.URL), turnReturningRunner{trace: NewTraceStore(repos.traceRepo)})
	if _, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, DialogID: 42, Message: "action", ActionType: models.ReminderActionPrompt,
		RemindAt: time.Now().Add(-time.Minute), RecurrenceInterval: 1,
	}); err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	events, err := repos.traceRepo.GetAllForDialog(reminderTestUserID, 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("expected an undelivered run to be discarded so the retry doesn't think it was reported, got %d events", len(events))
	}
}

// recordingQueue records enqueued events without running them.
type recordingQueue struct {
	mu     sync.Mutex
	events []repositories.NewDialogEvent
	err    error
}

func (q *recordingQueue) Enqueue(ctx context.Context, ev repositories.NewDialogEvent) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return q.err
	}
	q.events = append(q.events, ev)
	return nil
}

func TestReminderSchedulerClaimsAndQueuesWithoutFiring(t *testing.T) {
	repos := newReminderTestRepos(t)
	queue := &recordingQueue{}
	scheduler := NewReminderScheduler(repos.reminderRepo, queue)
	remindAt := time.Now().Add(-time.Minute).Truncate(time.Second)
	id, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, DialogID: 42, Message: "drink water", RemindAt: remindAt,
	})
	if err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	if len(queue.events) != 1 {
		t.Fatalf("expected one queued event, got %#v", queue.events)
	}
	ev := queue.events[0]
	payload, ok := ev.Payload.(reminderEventPayload)
	if ev.Kind != repositories.DialogEventKindReminder || ev.DialogID != 42 || !ok || payload.ReminderID != id || payload.RemindAt != remindAt.Unix() {
		t.Fatalf("expected the occurrence queued on its dialog, got %#v", ev)
	}
	reminder, err := repos.reminderRepo.GetReminderByID(id, reminderTestUserID)
	if err != nil {
		t.Fatal(err)
	}
	if !reminder.IsProcessing || reminder.IsFired {
		t.Fatal("a queued reminder should stay claimed and unfired until the actor fires it")
	}
}

func TestReminderSchedulerReleasesClaimWhenQueueingFails(t *testing.T) {
	repos := newReminderTestRepos(t)
	scheduler := NewReminderScheduler(repos.reminderRepo, &recordingQueue{err: errors.New("db locked")})
	id, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, Message: "drink water", RemindAt: time.Now().Add(-time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())

	reminder, err := repos.reminderRepo.GetReminderByID(id, reminderTestUserID)
	if err != nil {
		t.Fatal(err)
	}
	if reminder.IsProcessing || reminder.IsFired {
		t.Fatal("a reminder that couldn't be queued must be released and stay due")
	}
}

func TestReminderSchedulerStartStopAndRestart(t *testing.T) {
	repos := newReminderTestRepos(t)
	scheduler := NewReminderScheduler(repos.reminderRepo, &recordingQueue{})
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := scheduler.StartScheduler(ctx); err != nil {
			t.Fatal(err)
		}
		if err := scheduler.StartScheduler(ctx); err == nil {
			t.Fatal("expected a second Start while running to fail")
		}
		if err := scheduler.StopScheduler(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHandleReminderEventSkipsStaleEvents(t *testing.T) {
	repos := newReminderTestRepos(t)
	fakeTg := newFakeTelegramServer(t)
	_, firer := newSyncReminders(repos, newTestBot(t, fakeTg.server.URL), nil)
	user, err := repos.userRepo.GetUser(reminderTestUserID)
	if err != nil {
		t.Fatal(err)
	}
	remindAt := time.Now().Add(-time.Minute).Truncate(time.Second)

	newClaimed := func(t *testing.T) int64 {
		t.Helper()
		id, err := repos.reminderRepo.CreateReminder(models.Reminder{UserID: reminderTestUserID, Message: "stale", RemindAt: remindAt})
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := repos.reminderRepo.ClaimReminder(id, time.Now()); err != nil || !ok {
			t.Fatalf("claim: ok=%v err=%v", ok, err)
		}
		return id
	}

	cancelled := newClaimed(t)
	if err := repos.reminderRepo.CancelReminder(cancelled, reminderTestUserID); err != nil {
		t.Fatal(err)
	}
	released := newClaimed(t)
	if err := repos.reminderRepo.ReleaseReminderClaim(released); err != nil {
		t.Fatal(err)
	}
	moved := newClaimed(t)

	for name, ev := range map[string]reminderEventPayload{
		"cancelled":            {ReminderID: cancelled, RemindAt: remindAt.Unix()},
		"claim released":       {ReminderID: released, RemindAt: remindAt.Unix()},
		"different occurrence": {ReminderID: moved, RemindAt: remindAt.Add(-time.Hour).Unix()},
	} {
		payload, _ := json.Marshal(ev)
		if err := firer.HandleReminderEvent(context.Background(), user, payload); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if sent := fakeTg.sentMessages(); len(sent) != 0 {
		t.Fatalf("expected stale events to send nothing, got %#v", sent)
	}
}

// TestDispatcherStopCancelsAFloodedReminderAndReleasesIt runs the real scheduler,
// dispatcher and firer together: a reminder whose delivery is stuck in Telegram's flood
// wait must not hold up shutdown, and must stay due for after the restart.
func TestDispatcherStopCancelsAFloodedReminderAndReleasesIt(t *testing.T) {
	repos := newReminderTestRepos(t)
	flooded := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		select {
		case flooded <- struct{}{}:
		default:
		}
		_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 230","parameters":{"retry_after":230}}`))
	}))
	defer server.Close()

	traceStore := NewTraceStore(repos.traceRepo)
	firer := NewReminderFirer(repos.reminderRepo, repos.userRepo, repos.prefRepo, traceStore, newTestBot(t, server.URL),
		scheduledRunnerFunc(func(context.Context, models.User, models.Reminder) (bool, string, error) {
			return true, "scheduled answer", nil
		}))
	dispatcher := NewTurnDispatcher(repos.db, repositories.NewDialogEventRepo(repos.db), traceStore, &fakeChatHandler{}, firer, repos.userRepo)
	scheduler := NewReminderScheduler(repos.reminderRepo, dispatcher)

	id, err := repos.reminderRepo.CreateReminder(models.Reminder{
		UserID: reminderTestUserID, DialogID: 42, Message: "scheduled action", RemindAt: time.Now().Add(-time.Minute),
		ActionType: models.ReminderActionPrompt, ActionPrompt: "answer", RecurrenceInterval: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	scheduler.claimDueReminders(context.Background())
	select {
	case <-flooded:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduled delivery never attempted")
	}

	// Shutdown gives the stuck delivery its grace period, then cancels it.
	stopCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := dispatcher.Stop(stopCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected Stop to cancel the flood wait after its timeout, got %v", err)
	}
	reminder, err := repos.reminderRepo.GetReminderByID(id, reminderTestUserID)
	if err != nil {
		t.Fatal(err)
	}
	if reminder.IsProcessing || reminder.IsFired {
		t.Fatal("an interrupted delivery should release its claim without marking fired")
	}
}
