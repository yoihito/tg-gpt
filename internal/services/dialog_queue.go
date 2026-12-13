package services

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"vadimgribanov.com/tg-gpt/internal/database"
	"vadimgribanov.com/tg-gpt/internal/llm"
	"vadimgribanov.com/tg-gpt/internal/models"
	"vadimgribanov.com/tg-gpt/internal/repositories"
	"vadimgribanov.com/tg-gpt/pkg/logging"
)

// DialogQueue runs each dialog's queue (dialog_jobs) through a worker that takes
// one job at a time, in queue order:
//
//	for {
//	    job := next()         // the oldest pending job (plus the messages queued with it)
//	    if job == nil { exit }
//	    runJob(job)           // build context → Runner → emit → after-turn plugins
//	}
//
// Producers — Telegram handlers, /retry, the reminder poller — store a job and poke the
// dialog's worker, starting one if none is running. A worker exits when its queue is
// empty.
//
// A claimed job never mixes kinds: pending messages coalesce into one chat turn, while a
// reminder or a retry runs on its own. Messages that arrive during a chat turn are
// folded into it via Runner's mid-turn drain; messages that arrive during a reminder run
// wait for the next job. Jobs of one dialog never overlap, so their trace writes don't
// interleave. Besides scheduling, the queue writes claimed messages to the trace; what a
// cancelled turn leaves in history is up to its handler.
type DialogQueue struct {
	db         *database.DB
	jobs       *repositories.DialogJobRepo
	trace      *TraceStore
	chat       chatHandler
	reminders  reminderJobHandler
	users      userLoader
	maxPending int

	// rootCtx is cancelled to abort the jobs still running when Stop's grace period
	// ends.
	rootCtx  context.Context
	abortAll context.CancelFunc
	wg       sync.WaitGroup

	mu      sync.Mutex
	stopped bool                        // no new workers or jobs after Stop
	active  map[dialogKey]*dialogWorker // dialogs with a running worker
}

// chatHandler runs chat and retry jobs — satisfied by *TurnService.
type chatHandler interface {
	RunChatTurn(ctx context.Context, user models.User, turn TurnRef, inputs []UserInput, drainNewInputs func(context.Context) ([]UserInput, error)) error
	RegenerateAnswer(ctx context.Context, user models.User, dialogID, commandMsgID int64) error
}

// reminderJobHandler runs reminder jobs — satisfied by *ReminderFirer, which also
// owns the payload format.
type reminderJobHandler interface {
	HandleReminderJob(ctx context.Context, user models.User, payload json.RawMessage) error
}

type userLoader interface {
	GetUser(userID int64) (models.User, error)
}

// staleJobAge bounds which queued messages and retries Start still runs after a
// restart; older ones are discarded rather than answered out of the blue.
const staleJobAge = 6 * time.Hour

// ErrDialogBusy is returned by EnqueueRetry while the dialog is working.
var ErrDialogBusy = errors.New("dialog is busy")

// errUserCancelled is the cancel cause /cancel gives the job it stops.
var errUserCancelled = errors.New("cancelled by the user")

type dialogKey struct {
	userID   int64
	dialogID int64
}

// dialogWorker is a running worker's state, guarded by DialogQueue.mu.
type dialogWorker struct {
	// recheck is set when a job is queued while the worker runs, so the worker looks at
	// the queue again before exiting.
	recheck bool
	// cancel stops the job being claimed or run (nil between jobs). It exists before the
	// job is claimed, so a /cancel that arrives meanwhile still reaches it.
	cancel context.CancelCauseFunc
}

// claimedJob is what next took off the queue: a batch of messages, or one reminder or
// retry.
type claimedJob struct {
	kind   string
	inputs []UserInput            // message jobs
	record repositories.DialogJob // reminder and retry jobs
}

func NewDialogQueue(
	db *database.DB,
	jobs *repositories.DialogJobRepo,
	trace *TraceStore,
	chat chatHandler,
	reminders reminderJobHandler,
	users userLoader,
) *DialogQueue {
	rootCtx, abortAll := context.WithCancel(context.Background())
	return &DialogQueue{
		db:         db,
		jobs:       jobs,
		trace:      trace,
		chat:       chat,
		reminders:  reminders,
		users:      users,
		maxPending: 100,
		rootCtx:    rootCtx,
		abortAll:   abortAll,
		active:     make(map[dialogKey]*dialogWorker),
	}
}

// Start resumes every dialog that still has queued jobs (e.g. after a restart).
// Queued messages and retries older than staleJobAge are discarded first.
func (d *DialogQueue) Start(ctx context.Context) error {
	discarded, err := d.jobs.DiscardStaleUserJobs(ctx, time.Now().Add(-staleJobAge))
	if err != nil {
		return err
	}
	if discarded > 0 {
		slog.InfoContext(ctx, "Discarded stale queued messages and retries", "count", discarded)
	}
	refs, err := d.jobs.ListDialogsWithPending(ctx)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		d.poke(dialogKey{userID: ref.UserID, dialogID: ref.DialogID})
	}
	if len(refs) > 0 {
		slog.InfoContext(ctx, "Resumed dialogs with queued jobs", "count", len(refs))
	}
	return nil
}

// Stop lets the jobs in progress finish, without starting new ones, until ctx ends;
// then it cancels whatever is still running and waits for it to exit. Queued jobs,
// including ones enqueued after Stop, stay queued for the next Start.
func (d *DialogQueue) Stop(ctx context.Context) error {
	// Under the lock, so no poke can start a worker (wg.Add) once Wait may be running.
	d.mu.Lock()
	d.stopped = true
	d.mu.Unlock()
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		d.abortAll()
		return nil
	case <-ctx.Done():
		d.abortAll()
		<-done
		return ctx.Err()
	}
}

// Submit queues a chat message. Bursts of messages coalesce into one turn, which
// replies to the latest of them.
func (d *DialogQueue) Submit(ctx context.Context, user models.User, dialogID, tgMessageID int64, msg llm.Message) error {
	return d.Enqueue(ctx, repositories.NewDialogJob{
		UserID:      user.Id,
		DialogID:    dialogID,
		Kind:        repositories.JobKindMessage,
		Payload:     msg,
		TgMessageID: tgMessageID,
	})
}

// EnqueueRetry queues a /retry of the dialog's last exchange. While the dialog is
// working it returns ErrDialogBusy instead: the answer the user would retry isn't
// finished yet.
func (d *DialogQueue) EnqueueRetry(ctx context.Context, user models.User, dialogID, commandMsgID int64) error {
	if d.isActive(user.Id, dialogID) {
		return ErrDialogBusy
	}
	return d.Enqueue(ctx, repositories.NewDialogJob{
		UserID:      user.Id,
		DialogID:    dialogID,
		Kind:        repositories.JobKindRetry,
		Payload:     struct{}{},
		TgMessageID: commandMsgID,
	})
}

// Enqueue stores a job and pokes the dialog's worker. A duplicate Telegram message
// (see DialogJobRepo.Insert) isn't stored again but still pokes the worker. After
// Stop the job is still stored (Telegram has already acknowledged the update) and the
// next Start runs it.
func (d *DialogQueue) Enqueue(ctx context.Context, job repositories.NewDialogJob) error {
	inserted, err := d.jobs.Insert(ctx, job)
	if err != nil {
		return err
	}
	if !inserted {
		slog.InfoContext(ctx, "Telegram message already queued; ignoring the duplicate",
			"user_id", job.UserID, "dialog_id", job.DialogID, "tg_message_id", job.TgMessageID)
	}
	d.poke(dialogKey{userID: job.UserID, dialogID: job.DialogID})
	return nil
}

// CancelDialog cancels what the user has asked for so far in the dialog: queued
// messages and retries are discarded, and the chat or retry job in progress is
// stopped. A cancelled chat turn stays in history, noted as interrupted. Reminders,
// queued or running, are left alone.
func (d *DialogQueue) CancelDialog(ctx context.Context, userID, dialogID int64) error {
	err := d.jobs.DiscardPendingUserJobs(ctx, userID, dialogID)
	d.mu.Lock()
	if s := d.active[dialogKey{userID: userID, dialogID: dialogID}]; s != nil && s.cancel != nil {
		s.cancel(errUserCancelled)
	}
	d.mu.Unlock()
	return err
}

// poke makes sure the dialog's worker looks at its queue: it tells a running worker to
// recheck, or starts one.
func (d *DialogQueue) poke(key dialogKey) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if s, ok := d.active[key]; ok {
		s.recheck = true
		return
	}
	s := &dialogWorker{}
	d.active[key] = s
	d.wg.Add(1)
	go d.run(key, s)
}

// run is the dialog's worker. It runs jobs until the queue is empty, then exits —
// unless it was poked meanwhile. The exit decision and leaving d.active happen under
// one lock, so a poke either reaches this worker in time or starts a new one.
func (d *DialogQueue) run(key dialogKey, s *dialogWorker) {
	defer d.wg.Done()
	for {
		for !d.isStopped() {
			// Loaded per job, before claiming it: a failure leaves the jobs queued,
			// and a /change_model applies from the next job on.
			user, err := d.users.GetUser(key.userID)
			if err != nil {
				slog.Error("Failed to load user for dialog", "error", err, "user_id", key.userID, "dialog_id", key.dialogID)
				break
			}
			ctx, cancel := context.WithCancelCause(d.rootCtx)
			d.setCancel(s, cancel)
			job, err := d.next(d.rootCtx, key)
			if err == nil && job != nil {
				d.runJob(ctx, key, s, user, job)
			}
			d.setCancel(s, nil)
			cancel(nil)
			if err != nil {
				if d.rootCtx.Err() == nil {
					// The jobs stay queued; the next poke or Start retries them.
					slog.Error("Failed to claim the next dialog job", "error", err, "user_id", key.userID, "dialog_id", key.dialogID)
				}
				break
			}
			if job == nil {
				break
			}
		}

		d.mu.Lock()
		if !s.recheck || d.stopped {
			delete(d.active, key)
			d.mu.Unlock()
			return
		}
		s.recheck = false
		d.mu.Unlock()
	}
}

// next claims the next job in one transaction: the oldest pending job, plus the
// messages queued with it if it is a message. Nil means the queue is empty.
func (d *DialogQueue) next(ctx context.Context, key dialogKey) (*claimedJob, error) {
	var job *claimedJob
	err := d.db.WithTx(ctx, func(tx *sql.Tx) error {
		for {
			oldest, err := d.jobs.OldestPendingTx(tx, key.userID, key.dialogID)
			if err != nil || oldest == nil {
				return err
			}
			if oldest.Kind != repositories.JobKindMessage {
				if err := d.jobs.MarkClaimedTx(tx, oldest.ID); err != nil {
					return err
				}
				job = &claimedJob{kind: oldest.Kind, record: *oldest}
				return nil
			}
			inputs, err := d.claimMessagesTx(tx, key)
			if err != nil {
				return err
			}
			if len(inputs) > 0 {
				job = &claimedJob{kind: oldest.Kind, inputs: inputs}
				return nil
			}
			// Every pending message was unreadable and got discarded; look again.
		}
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

// claimMessagesTx writes the dialog's pending messages (those queued before any other
// pending job) to the trace as user_msg events and marks them claimed. A message
// whose payload can't be read is discarded rather than blocking the queue.
func (d *DialogQueue) claimMessagesTx(tx *sql.Tx, key dialogKey) ([]UserInput, error) {
	pending, err := d.jobs.ListPendingMessagesTx(tx, key.userID, key.dialogID, d.maxPending)
	if err != nil || len(pending) == 0 {
		return nil, err
	}
	msgs := make([]UserMsgBatchInput, 0, len(pending))
	inputs := make([]UserInput, 0, len(pending))
	for _, job := range pending {
		msg, err := job.Message()
		if err != nil {
			slog.Error("Discarding unreadable queued message", "error", err, "job_id", job.ID)
			if err := d.jobs.MarkDiscardedTx(tx, job.ID); err != nil {
				return nil, err
			}
			continue
		}
		if err := d.jobs.MarkClaimedTx(tx, job.ID); err != nil {
			return nil, err
		}
		var tgMsgID int64
		if job.TgMessageID != nil {
			tgMsgID = *job.TgMessageID
		}
		msgs = append(msgs, UserMsgBatchInput{Message: msg, TgMessageID: tgMsgID})
		inputs = append(inputs, UserInput{TgMessageID: tgMsgID, Message: msg})
	}
	if len(inputs) == 0 {
		return nil, nil
	}
	traceIDs, err := d.trace.AppendUserMsgBatchTx(tx, key.userID, key.dialogID, msgs)
	if err != nil {
		return nil, err
	}
	if len(traceIDs) != len(inputs) {
		return nil, fmt.Errorf("claimed message trace ids mismatch: got %d want %d", len(traceIDs), len(inputs))
	}
	for i := range inputs {
		inputs[i].TraceID = traceIDs[i]
	}
	return inputs, nil
}

// runJob runs one claimed job. ctx is the job's context, which /cancel may already
// have cancelled while the job was being claimed; the handler then stops at its first
// step and records the interruption itself. Reminders ignore /cancel by design: a scheduled
// action, once started, runs to completion.
func (d *DialogQueue) runJob(ctx context.Context, key dialogKey, s *dialogWorker, user models.User, job *claimedJob) {
	if job.kind == repositories.JobKindReminder {
		d.setCancel(s, nil)
		ctx = d.rootCtx
	}
	ctx = logging.WithDialogJob(ctx, key.userID, key.dialogID, job.record.ID)

	var err error
	switch job.kind {
	case repositories.JobKindMessage:
		err = d.runChatJob(ctx, key, user, job.inputs)
	case repositories.JobKindReminder:
		err = d.reminders.HandleReminderJob(ctx, user, job.record.Payload)
	case repositories.JobKindRetry:
		var cmdMsgID int64
		if job.record.TgMessageID != nil {
			cmdMsgID = *job.record.TgMessageID
		}
		err = d.chat.RegenerateAnswer(ctx, user, key.dialogID, cmdMsgID)
	default:
		err = fmt.Errorf("unknown dialog job kind %q", job.kind)
	}
	if err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "Dialog job failed", "error", err, "kind", job.kind)
	}
}

func (d *DialogQueue) runChatJob(ctx context.Context, key dialogKey, user models.User, inputs []UserInput) error {
	turn := TurnRef{UserID: key.userID, DialogID: key.dialogID, FirstUserMsgID: inputs[0].TraceID}
	drain := func(ctx context.Context) ([]UserInput, error) {
		var drained []UserInput
		err := d.db.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			drained, err = d.claimMessagesTx(tx, key)
			return err
		})
		return drained, err
	}
	return d.chat.RunChatTurn(ctx, user, turn, inputs, drain)
}

func (d *DialogQueue) setCancel(s *dialogWorker, cancel context.CancelCauseFunc) {
	d.mu.Lock()
	s.cancel = cancel
	d.mu.Unlock()
}

func (d *DialogQueue) isStopped() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopped
}

// isActive reports whether the dialog's worker is running.
func (d *DialogQueue) isActive(userID, dialogID int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.active[dialogKey{userID: userID, dialogID: dialogID}]
	return ok
}
