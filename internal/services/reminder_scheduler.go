package services

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	tele "gopkg.in/telebot.v3"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
	"vadimgribanov.com/tg-gpt/internal/telegram_utils"
)

const scheduledDeliveryTimeout = 30 * time.Second
const reminderWorkers = 4

type ScheduledActionRunner interface {
	// RunScheduledAction runs the scheduled prompt and reports whether the agent decided
	// there was anything worth telling the user (via its notify_user tool) — Notified is
	// false, with an empty Message, whenever the agent checked but found nothing new. On
	// error, the run must leave no trace of itself behind.
	RunScheduledAction(ctx context.Context, user models.User, reminder models.Reminder) (ScheduledActionResult, error)
}

type ScheduledActionResult struct {
	Notified bool
	Message  string
	// Discard removes everything the run wrote to the dialog's trace. The scheduler
	// calls it when Message could not be delivered: otherwise the retry would see its
	// own earlier notify_user call in history, conclude the news was already reported,
	// and stay silent — losing the message for good. Nil means nothing to discard.
	Discard func() error
}

// DialogGate serializes non-chat work on a dialog with its chat turns — satisfied by
// *TurnDispatcher. ran=false means a turn is active and fn was not called.
type DialogGate interface {
	TryRunExclusive(ctx context.Context, user models.User, dialogID int64, fn func(context.Context) error) (ran bool, err error)
}

// ReminderScheduler owns the reminder lifecycle once a reminder exists: polling for due
// reminders, claiming and firing them, and rescheduling recurring ones. It owns no
// tool-call parsing or validation — see ReminderTools for how reminders get created.
type ReminderScheduler struct {
	reminderRepo *repositories.ReminderRepo
	userRepo     *repositories.UserRepo
	prefRepo     *repositories.PreferenceRepo
	trace        *TraceStore
	bot          *tele.Bot
	actionRunner ScheduledActionRunner
	dialogGate   DialogGate

	ticker          *time.Ticker
	cancel          context.CancelFunc
	workers         chan struct{}
	activeUsers     sync.Map
	deliveryTimeout time.Duration
	wg              sync.WaitGroup
	mu              sync.Mutex
	isRunning       bool
}

func NewReminderScheduler(
	reminderRepo *repositories.ReminderRepo,
	userRepo *repositories.UserRepo,
	prefRepo *repositories.PreferenceRepo,
	trace *TraceStore,
	bot *tele.Bot,
) *ReminderScheduler {
	return &ReminderScheduler{
		reminderRepo:    reminderRepo,
		userRepo:        userRepo,
		prefRepo:        prefRepo,
		trace:           trace,
		bot:             bot,
		workers:         make(chan struct{}, reminderWorkers),
		deliveryTimeout: scheduledDeliveryTimeout,
	}
}

func (s *ReminderScheduler) SetScheduledActionRunner(actionRunner ScheduledActionRunner) {
	s.actionRunner = actionRunner
}

// SetDialogGate makes every reminder fire as an exclusive turn of its dialog. Without
// it (tests), reminders fire directly.
func (s *ReminderScheduler) SetDialogGate(gate DialogGate) {
	s.dialogGate = gate
}

func (s *ReminderScheduler) StartScheduler(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isRunning {
		return fmt.Errorf("scheduler already running")
	}
	ctx, s.cancel = context.WithCancel(ctx)
	s.ticker = time.NewTicker(30 * time.Second)
	s.isRunning = true
	s.wg.Add(1)
	go s.schedulerLoop(ctx)
	slog.InfoContext(ctx, "Reminder scheduler started")
	return nil
}

func (s *ReminderScheduler) StopScheduler(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isRunning {
		return nil
	}
	slog.InfoContext(ctx, "Stopping reminder scheduler")
	s.cancel()
	s.ticker.Stop()
	s.wg.Wait()
	s.isRunning = false
	slog.InfoContext(ctx, "Reminder scheduler stopped")
	return nil
}

func (s *ReminderScheduler) schedulerLoop(ctx context.Context) {
	defer s.wg.Done()
	slog.InfoContext(ctx, "Scheduler loop started")
	for {
		select {
		case <-ctx.Done():
			slog.InfoContext(ctx, "Scheduler loop stopping")
			return
		case <-s.ticker.C:
			s.checkAndFireReminders(ctx)
		}
	}
}

func (s *ReminderScheduler) checkAndFireReminders(ctx context.Context) {
	dueReminders, err := s.reminderRepo.GetDueReminders(time.Now())
	if err != nil {
		slog.ErrorContext(ctx, "Failed to fetch due reminders", "error", err)
		return
	}
	if len(dueReminders) == 0 {
		return
	}
	slog.InfoContext(ctx, "Found due reminders", "count", len(dueReminders))
	for _, reminder := range dueReminders {
		if ctx.Err() != nil {
			return
		}
		select {
		case s.workers <- struct{}{}:
			if _, busy := s.activeUsers.LoadOrStore(reminder.UserID, struct{}{}); busy {
				<-s.workers
				continue
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer s.activeUsers.Delete(reminder.UserID)
				defer func() { <-s.workers }()
				if ctx.Err() == nil {
					s.fireReminder(ctx, reminder)
				}
			}()
		default:
			// Unclaimed reminders remain due and will be picked up on the next tick.
			return
		}
	}
}

// fireReminder runs the reminder as an exclusive turn of its dialog: both kinds write to
// the dialog's trace, and interleaving those writes with a running chat turn would split
// that turn's tool-call/tool-result pairs and corrupt every later replay. If the dialog
// is busy, the reminder is left unclaimed and still due, so the next tick retries it.
func (s *ReminderScheduler) fireReminder(ctx context.Context, reminder models.Reminder) {
	user, err := s.userRepo.GetUser(reminder.UserID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to get user for reminder", "error", err, "user_id", reminder.UserID)
		return
	}

	fire := func(ctx context.Context) error {
		s.fireClaimed(ctx, user, reminder)
		return nil
	}
	if s.dialogGate == nil {
		_ = fire(ctx)
		return
	}
	ran, _ := s.dialogGate.TryRunExclusive(ctx, user, reminder.DialogID, fire)
	if !ran {
		slog.InfoContext(ctx, "Dialog busy; deferring reminder to next tick",
			"reminder_id", reminder.ID, "user_id", reminder.UserID, "dialog_id", reminder.DialogID)
	}
}

func (s *ReminderScheduler) fireClaimed(ctx context.Context, user models.User, reminder models.Reminder) {
	slog.InfoContext(ctx, "Firing reminder", "reminder_id", reminder.ID, "user_id", reminder.UserID)

	claimed, err := s.reminderRepo.ClaimReminder(reminder.ID, time.Now())
	if err != nil {
		slog.ErrorContext(ctx, "Failed to claim reminder", "error", err, "reminder_id", reminder.ID)
		return
	}
	if !claimed {
		slog.InfoContext(ctx, "Reminder already claimed or closed", "reminder_id", reminder.ID)
		return
	}

	if reminder.ActionType == models.ReminderActionPrompt {
		s.fireScheduledAction(ctx, user, reminder)
		return
	}

	naturalMessages := []string{
		"Hey! Just wanted to remind you: %s",
		"Hi there! You asked me to remind you: %s",
		"Reminder! Don't forget: %s",
		"Hey, it's time! Remember: %s",
		"Quick reminder: %s",
		"Just a heads up: %s",
	}
	messageFormat := naturalMessages[time.Now().UnixNano()%int64(len(naturalMessages))]
	naturalMessage := fmt.Sprintf(messageFormat, reminder.Message)

	sentMsg, err := s.bot.Send(&tele.User{ID: user.ChatId}, naturalMessage, &tele.SendOptions{ThreadID: int(reminder.DialogID)})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to send reminder", "error", err, "reminder_id", reminder.ID)
		s.releaseReminderClaim(ctx, reminder.ID)
		return
	}

	if err := s.userRepo.Touch(user.Id, time.Now().Unix()); err != nil {
		slog.ErrorContext(ctx, "Failed to update user last interaction", "error", err, "user_id", reminder.UserID)
	}

	// Reminders fire into the thread (dialog) that created them, so a later message in
	// that same thread can reference what the reminder said.
	syntheticUserText := fmt.Sprintf("[Reminder triggered for: %s]", reminder.Message)
	if err := s.trace.RecordReminderFire(user.Id, reminder.DialogID, syntheticUserText, naturalMessage, int64(sentMsg.ID)); err != nil {
		slog.ErrorContext(ctx, "Failed to save reminder to trace", "error", err, "reminder_id", reminder.ID)
	}

	if reminder.IsRecurring && !reminder.HasExpiredRecurrence() {
		s.rescheduleRecurring(ctx, reminder)
		return
	}

	if err := s.reminderRepo.MarkReminderFired(reminder.ID, time.Now()); err != nil {
		slog.ErrorContext(ctx, "Failed to mark reminder as fired", "error", err, "reminder_id", reminder.ID)
	}
	slog.InfoContext(ctx, "Reminder fired", "reminder_id", reminder.ID)
}

func (s *ReminderScheduler) fireScheduledAction(ctx context.Context, user models.User, reminder models.Reminder) {
	if s.actionRunner == nil {
		slog.ErrorContext(ctx, "No scheduled action runner configured", "reminder_id", reminder.ID)
		s.releaseReminderClaim(ctx, reminder.ID)
		return
	}

	result, err := s.actionRunner.RunScheduledAction(ctx, user, reminder)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to run scheduled action", "error", err, "reminder_id", reminder.ID)
		s.releaseReminderClaim(ctx, reminder.ID)
		return
	}

	if !result.Notified {
		slog.InfoContext(ctx, "Scheduled check completed with nothing to report", "reminder_id", reminder.ID)
	} else {
		deliveryCtx, cancel := context.WithTimeout(ctx, s.deliveryTimeout)
		if err := telegram_utils.SendChunked(deliveryCtx, s.bot, &tele.User{ID: user.ChatId}, int(reminder.DialogID), result.Message); err != nil {
			cancel()
			slog.ErrorContext(ctx, "Failed to send scheduled action result", "error", err, "reminder_id", reminder.ID)
			if result.Discard != nil {
				if derr := result.Discard(); derr != nil {
					slog.ErrorContext(ctx, "Failed to discard undelivered scheduled run from trace", "error", derr, "reminder_id", reminder.ID)
				}
			}
			s.releaseReminderClaim(ctx, reminder.ID)
			return
		}
		cancel()
	}

	if reminder.IsRecurring && !reminder.HasExpiredRecurrence() {
		s.rescheduleRecurring(ctx, reminder)
		return
	}

	if err := s.reminderRepo.MarkReminderFired(reminder.ID, time.Now()); err != nil {
		slog.ErrorContext(ctx, "Failed to mark scheduled action as fired", "error", err, "reminder_id", reminder.ID)
	}
	slog.InfoContext(ctx, "Scheduled action fired", "reminder_id", reminder.ID)
}

func (s *ReminderScheduler) releaseReminderClaim(ctx context.Context, reminderID int64) {
	if err := s.reminderRepo.ReleaseReminderClaim(reminderID); err != nil {
		slog.ErrorContext(ctx, "Failed to release reminder claim", "error", err, "reminder_id", reminderID)
	}
}

// maxCatchUpSteps caps nextFutureOccurrence's fast-forward loop — purely a safety
// valve against an unforeseen infinite loop, never expected to actually bind (even an
// hourly reminder left untouched for a couple of years is a few tens of thousands of
// steps).
const maxCatchUpSteps = 100000

func (s *ReminderScheduler) rescheduleRecurring(ctx context.Context, reminder models.Reminder) {
	loc, err := lookupUserTimezone(s.prefRepo, reminder.UserID)
	if err != nil {
		slog.WarnContext(ctx, "No timezone preference for recurring reminder; falling back to UTC", "error", err, "reminder_id", reminder.ID)
		loc = time.UTC
	}

	nextTime := nextFutureOccurrence(reminder, loc, time.Now())
	if nextTime == nil {
		// Recurrence ended (past until-date or unsupported type) — close it out.
		if err := s.reminderRepo.MarkReminderFired(reminder.ID, time.Now()); err != nil {
			slog.ErrorContext(ctx, "Failed to mark expired recurring reminder", "error", err, "reminder_id", reminder.ID)
		}
		slog.InfoContext(ctx, "Recurring reminder closed (no more occurrences)", "reminder_id", reminder.ID)
		return
	}

	if err := s.reminderRepo.UpdateNextOccurrence(reminder.ID, *nextTime, time.Now()); err != nil {
		slog.ErrorContext(ctx, "Failed to update next occurrence", "error", err, "reminder_id", reminder.ID)
		return
	}
	slog.InfoContext(ctx, "Recurring reminder rescheduled",
		"reminder_id", reminder.ID,
		"next_time", nextTime,
	)
}

// nextFutureOccurrence fast-forwards through any occurrences that have already
// elapsed — e.g. the reminder's base RemindAt drifted behind now because the scheduler
// was down, or because interval*unit is small (hourly) relative to how far behind it
// fell — without firing the reminder for each skipped slot. CalculateNextOccurrence by
// itself only ever advances one interval from RemindAt (by design, to avoid drift from
// polling lag); chaining it here just finds the first result that's actually still in
// the future before persisting, the same way a cron implementation skips missed runs
// instead of bursting through all of them.
func nextFutureOccurrence(reminder models.Reminder, loc *time.Location, now time.Time) *time.Time {
	for i := 0; i < maxCatchUpSteps; i++ {
		next := reminder.CalculateNextOccurrence(loc)
		if next == nil || next.After(now) {
			return next
		}
		reminder.RemindAt = *next
	}
	return &reminder.RemindAt
}
