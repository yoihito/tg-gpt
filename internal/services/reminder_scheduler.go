package services

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
)

// DialogEventQueue queues work on a dialog — satisfied by *TurnDispatcher.
type DialogEventQueue interface {
	Enqueue(ctx context.Context, user models.User, ev repositories.NewDialogEvent) error
}

// ReminderScheduler is the producer half of reminders: a 30s tick that claims every due
// reminder and queues it on its dialog. The dialog's actor then fires it through
// ReminderFirer, so reminder runs never interleave with chat turns in the same trace.
// A claim older than 30 minutes is reclaimable (see GetDueReminders); if that
// reminder's event is still queued behind a long turn, the reclaim queues a second
// event for the same occurrence, which ReminderFirer skips as no longer due.
type ReminderScheduler struct {
	reminderRepo *repositories.ReminderRepo
	userRepo     *repositories.UserRepo
	queue        DialogEventQueue

	ticker    *time.Ticker
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	mu        sync.Mutex
	isRunning bool
}

func NewReminderScheduler(
	reminderRepo *repositories.ReminderRepo,
	userRepo *repositories.UserRepo,
	queue DialogEventQueue,
) *ReminderScheduler {
	return &ReminderScheduler{
		reminderRepo: reminderRepo,
		userRepo:     userRepo,
		queue:        queue,
	}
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
			s.claimDueReminders(ctx)
		}
	}
}

// claimDueReminders claims every due reminder and queues it on its dialog.
func (s *ReminderScheduler) claimDueReminders(ctx context.Context) {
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
		s.claimAndEnqueue(ctx, reminder)
	}
}

func (s *ReminderScheduler) claimAndEnqueue(ctx context.Context, reminder models.Reminder) {
	claimed, err := s.reminderRepo.ClaimReminder(reminder.ID, time.Now())
	if err != nil {
		slog.ErrorContext(ctx, "Failed to claim reminder", "error", err, "reminder_id", reminder.ID)
		return
	}
	if !claimed {
		slog.InfoContext(ctx, "Reminder already claimed or closed", "reminder_id", reminder.ID)
		return
	}
	user, err := s.userRepo.GetUser(reminder.UserID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to get user for reminder", "error", err, "user_id", reminder.UserID)
		releaseReminderClaim(ctx, s.reminderRepo, reminder.ID)
		return
	}
	if err := s.queue.Enqueue(ctx, user, reminderEvent(reminder)); err != nil {
		slog.ErrorContext(ctx, "Failed to queue reminder", "error", err, "reminder_id", reminder.ID)
		releaseReminderClaim(ctx, s.reminderRepo, reminder.ID)
	}
}

func releaseReminderClaim(ctx context.Context, repo *repositories.ReminderRepo, reminderID int64) {
	if err := repo.ReleaseReminderClaim(reminderID); err != nil {
		slog.ErrorContext(ctx, "Failed to release reminder claim", "error", err, "reminder_id", reminderID)
	}
}
