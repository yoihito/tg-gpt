package services

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	tele "gopkg.in/telebot.v3"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
	"vadimgribanov.com/tg-gpt/internal/telegram_utils"
)

const scheduledDeliveryTimeout = 30 * time.Second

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
	// Turn identifies what the run wrote to the dialog's trace. The firer discards it
	// when Message could not be delivered: otherwise the retry would see its own earlier
	// notify_user call in history, conclude the news was already reported, and stay
	// silent — losing the message for good.
	Turn TurnContext
}

// reminderEventPayload identifies one occurrence of a reminder: RemindAt pins the
// occurrence, so a stale event for an occurrence already handled is skipped.
type reminderEventPayload struct {
	ReminderID int64 `json:"reminder_id"`
	RemindAt   int64 `json:"remind_at"`
}

// reminderEvent is the dialog event for a claimed reminder occurrence. Queuing the same
// occurrence twice (a stale claim reclaimed while its event still waits) is harmless:
// HandleReminderEvent skips an occurrence that is no longer claimed and due.
func reminderEvent(reminder models.Reminder) repositories.NewDialogEvent {
	return repositories.NewDialogEvent{
		UserID:   reminder.UserID,
		DialogID: reminder.DialogID,
		Kind:     repositories.DialogEventKindReminder,
		Payload:  reminderEventPayload{ReminderID: reminder.ID, RemindAt: reminder.RemindAt.Unix()},
	}
}

// ReminderFirer is the handler half of reminders: the dialog's actor calls
// HandleReminderEvent for each queued occurrence, and the firer sends the reminder or
// runs its scheduled action, then reschedules recurring ones. It owns no tool-call
// parsing or validation — see ReminderTools for how reminders get created.
type ReminderFirer struct {
	reminderRepo    *repositories.ReminderRepo
	userRepo        *repositories.UserRepo
	prefRepo        *repositories.PreferenceRepo
	trace           *TraceStore
	bot             *tele.Bot
	actionRunner    ScheduledActionRunner
	deliveryTimeout time.Duration
}

func NewReminderFirer(
	reminderRepo *repositories.ReminderRepo,
	userRepo *repositories.UserRepo,
	prefRepo *repositories.PreferenceRepo,
	trace *TraceStore,
	bot *tele.Bot,
	actionRunner ScheduledActionRunner,
) *ReminderFirer {
	return &ReminderFirer{
		reminderRepo:    reminderRepo,
		userRepo:        userRepo,
		prefRepo:        prefRepo,
		trace:           trace,
		bot:             bot,
		actionRunner:    actionRunner,
		deliveryTimeout: scheduledDeliveryTimeout,
	}
}

// HandleReminderEvent fires one queued reminder occurrence. The event is skipped if the
// reminder changed since it was queued: cancelled, already fired, claim released, or
// rescheduled to another occurrence.
func (f *ReminderFirer) HandleReminderEvent(ctx context.Context, user models.User, payload json.RawMessage) error {
	var ev reminderEventPayload
	if err := json.Unmarshal(payload, &ev); err != nil {
		return fmt.Errorf("parse reminder event: %w", err)
	}
	reminder, err := f.reminderRepo.GetReminderByID(ev.ReminderID, user.Id)
	if err != nil {
		return fmt.Errorf("load reminder %d: %w", ev.ReminderID, err)
	}
	if reminder.IsCancelled || reminder.IsFired || !reminder.IsProcessing || reminder.RemindAt.Unix() != ev.RemindAt {
		slog.InfoContext(ctx, "Skipping stale reminder event", "reminder_id", reminder.ID,
			"cancelled", reminder.IsCancelled, "fired", reminder.IsFired, "claimed", reminder.IsProcessing)
		return nil
	}
	f.fire(ctx, user, *reminder)
	return nil
}

func (f *ReminderFirer) fire(ctx context.Context, user models.User, reminder models.Reminder) {
	slog.InfoContext(ctx, "Firing reminder", "reminder_id", reminder.ID, "user_id", reminder.UserID)

	if reminder.ActionType == models.ReminderActionPrompt {
		f.fireScheduledAction(ctx, user, reminder)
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

	deliveryCtx, cancel := context.WithTimeout(ctx, f.deliveryTimeout)
	sentMsg, err := telegram_utils.Send(deliveryCtx, f.bot, &tele.User{ID: user.ChatId}, int(reminder.DialogID), naturalMessage)
	cancel()
	if err != nil {
		slog.ErrorContext(ctx, "Failed to send reminder", "error", err, "reminder_id", reminder.ID)
		releaseReminderClaim(ctx, f.reminderRepo, reminder.ID)
		return
	}

	if err := f.userRepo.Touch(user.Id, time.Now().Unix()); err != nil {
		slog.ErrorContext(ctx, "Failed to update user last interaction", "error", err, "user_id", reminder.UserID)
	}

	// Reminders fire into the thread (dialog) that created them, so a later message in
	// that same thread can reference what the reminder said.
	syntheticUserText := fmt.Sprintf("[Reminder triggered for: %s]", reminder.Message)
	if err := f.trace.RecordReminderFire(user.Id, reminder.DialogID, syntheticUserText, naturalMessage, int64(sentMsg.ID)); err != nil {
		slog.ErrorContext(ctx, "Failed to save reminder to trace", "error", err, "reminder_id", reminder.ID)
	}

	f.finish(ctx, reminder, "Reminder fired")
}

func (f *ReminderFirer) fireScheduledAction(ctx context.Context, user models.User, reminder models.Reminder) {
	result, err := f.actionRunner.RunScheduledAction(ctx, user, reminder)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to run scheduled action", "error", err, "reminder_id", reminder.ID)
		releaseReminderClaim(ctx, f.reminderRepo, reminder.ID)
		return
	}

	if !result.Notified {
		slog.InfoContext(ctx, "Scheduled check completed with nothing to report", "reminder_id", reminder.ID)
	} else {
		deliveryCtx, cancel := context.WithTimeout(ctx, f.deliveryTimeout)
		err := telegram_utils.SendChunked(deliveryCtx, f.bot, &tele.User{ID: user.ChatId}, int(reminder.DialogID), result.Message)
		cancel()
		if err != nil {
			slog.ErrorContext(ctx, "Failed to send scheduled action result", "error", err, "reminder_id", reminder.ID)
			if derr := f.trace.DiscardTurn(result.Turn); derr != nil {
				slog.ErrorContext(ctx, "Failed to discard undelivered scheduled run from trace", "error", derr, "reminder_id", reminder.ID)
			}
			releaseReminderClaim(ctx, f.reminderRepo, reminder.ID)
			return
		}
	}

	f.finish(ctx, reminder, "Scheduled action fired")
}

// finish reschedules a recurring reminder or marks a one-shot reminder fired.
func (f *ReminderFirer) finish(ctx context.Context, reminder models.Reminder, done string) {
	if reminder.IsRecurring && !reminder.HasExpiredRecurrence() {
		f.rescheduleRecurring(ctx, reminder)
		return
	}
	if err := f.reminderRepo.MarkReminderFired(reminder.ID, time.Now()); err != nil {
		slog.ErrorContext(ctx, "Failed to mark reminder as fired", "error", err, "reminder_id", reminder.ID)
	}
	slog.InfoContext(ctx, done, "reminder_id", reminder.ID)
}

// maxCatchUpSteps caps nextFutureOccurrence's fast-forward loop — purely a safety
// valve against an unforeseen infinite loop, never expected to actually bind (even an
// hourly reminder left untouched for a couple of years is a few tens of thousands of
// steps).
const maxCatchUpSteps = 100000

func (f *ReminderFirer) rescheduleRecurring(ctx context.Context, reminder models.Reminder) {
	loc, err := lookupUserTimezone(f.prefRepo, reminder.UserID)
	if err != nil {
		slog.WarnContext(ctx, "No timezone preference for recurring reminder; falling back to UTC", "error", err, "reminder_id", reminder.ID)
		loc = time.UTC
	}

	nextTime := nextFutureOccurrence(reminder, loc, time.Now())
	if nextTime == nil {
		// Recurrence ended (past until-date or unsupported type) — close it out.
		if err := f.reminderRepo.MarkReminderFired(reminder.ID, time.Now()); err != nil {
			slog.ErrorContext(ctx, "Failed to mark expired recurring reminder", "error", err, "reminder_id", reminder.ID)
		}
		slog.InfoContext(ctx, "Recurring reminder closed (no more occurrences)", "reminder_id", reminder.ID)
		return
	}

	if err := f.reminderRepo.UpdateNextOccurrence(reminder.ID, *nextTime, time.Now()); err != nil {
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
