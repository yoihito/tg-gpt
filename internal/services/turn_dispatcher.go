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

// TurnDispatcher runs each dialog's queue (dialog_events) through a worker that takes
// one unit of work at a time, in queue order:
//
//	for {
//	    work := next()        // the oldest pending event (plus the messages queued with it)
//	    if work == nil { exit }
//	    handle(work)          // build context → Runner → emit → after-turn plugins
//	}
//
// Producers — Telegram handlers, /retry, the reminder scheduler — store an event and
// poke the dialog's worker, starting one if none is running. A worker exits when its
// queue is empty.
//
// Units never mix kinds: pending messages coalesce into one chat turn, while a reminder
// or a retry runs on its own. Messages that arrive during a chat turn are folded into it
// via Runner's mid-turn drain; messages that arrive during a reminder run wait for the
// next unit. Units of one dialog never overlap, so their trace writes don't interleave.
// Besides scheduling, the dispatcher writes queued messages to the trace when it takes
// them, and notes a chat turn the user cancelled.
type TurnDispatcher struct {
	db         *database.DB
	events     *repositories.DialogEventRepo
	trace      *TraceStore
	chat       chatHandler
	reminders  reminderEventHandler
	users      userLoader
	maxPending int

	// rootCtx is cancelled to abort the units still running when Stop's grace period
	// ends.
	rootCtx  context.Context
	abortAll context.CancelFunc
	wg       sync.WaitGroup

	mu      sync.Mutex
	stopped bool                             // no new workers or units after Stop
	active  map[conversationKey]*dialogState // dialogs with a running worker
}

// chatHandler runs chat units — satisfied by *TextService.
type chatHandler interface {
	RunQueuedTurn(ctx context.Context, user models.User, mctx TurnContext, inputs []UserInput, drainNewInputs func(context.Context) ([]UserInput, error)) error
	Retry(ctx context.Context, user models.User, dialogID, commandMsgID int64) error
}

// reminderEventHandler runs reminder units — satisfied by *ReminderFirer, which also
// owns the payload format.
type reminderEventHandler interface {
	HandleReminderEvent(ctx context.Context, user models.User, payload json.RawMessage) error
}

type userLoader interface {
	GetUser(userID int64) (models.User, error)
}

// staleEventAge bounds which queued messages and retries Start still runs after a
// restart; older ones are discarded rather than answered out of the blue.
const staleEventAge = 6 * time.Hour

// interruptedNote is recorded as the answer to a chat turn the user cancelled, so later
// turns see that the request was interrupted on purpose rather than left unanswered.
const interruptedNote = "[Interrupted by the user before this answer was finished. Any tool it had started may have partially run.]"

// ErrDialogBusy is returned by EnqueueRetry while the dialog is working.
var ErrDialogBusy = errors.New("dialog is busy")

// errUserCancelled is the cancel cause /cancel gives the unit it stops.
var errUserCancelled = errors.New("cancelled by the user")

type conversationKey struct {
	userID   int64
	dialogID int64
}

// dialogState is a running worker's state, guarded by TurnDispatcher.mu.
type dialogState struct {
	// dirty is set when an event is queued while the worker runs, so the worker looks
	// at the queue again before exiting.
	dirty bool
	// cancel stops the unit being taken or run (nil between units). It exists before
	// the unit is taken, so a /cancel that arrives meanwhile still reaches it.
	cancel context.CancelCauseFunc
}

type dialogWork struct {
	kind   string
	inputs []UserInput              // message units
	event  repositories.DialogEvent // reminder and retry units
}

func NewTurnDispatcher(
	db *database.DB,
	events *repositories.DialogEventRepo,
	trace *TraceStore,
	chat chatHandler,
	reminders reminderEventHandler,
	users userLoader,
) *TurnDispatcher {
	rootCtx, abortAll := context.WithCancel(context.Background())
	return &TurnDispatcher{
		db:         db,
		events:     events,
		trace:      trace,
		chat:       chat,
		reminders:  reminders,
		users:      users,
		maxPending: 100,
		rootCtx:    rootCtx,
		abortAll:   abortAll,
		active:     make(map[conversationKey]*dialogState),
	}
}

// Start resumes every dialog that still has queued events (e.g. after a restart).
// Queued messages and retries older than staleEventAge are discarded first.
func (d *TurnDispatcher) Start(ctx context.Context) error {
	discarded, err := d.events.DiscardStaleUserEvents(ctx, time.Now().Add(-staleEventAge))
	if err != nil {
		return err
	}
	if discarded > 0 {
		slog.InfoContext(ctx, "Discarded stale queued messages and retries", "count", discarded)
	}
	refs, err := d.events.ListDialogsWithPending(ctx)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		d.poke(conversationKey{userID: ref.UserID, dialogID: ref.DialogID})
	}
	if len(refs) > 0 {
		slog.InfoContext(ctx, "Resumed dialogs with queued events", "count", len(refs))
	}
	return nil
}

// Stop lets the units in progress finish, without starting new ones, until ctx ends;
// then it cancels whatever is still running and waits for it to exit. Queued events,
// including ones enqueued after Stop, stay queued for the next Start.
func (d *TurnDispatcher) Stop(ctx context.Context) error {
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
func (d *TurnDispatcher) Submit(ctx context.Context, user models.User, dialogID, tgMessageID int64, msg llm.Message) error {
	return d.Enqueue(ctx, repositories.NewDialogEvent{
		UserID:      user.Id,
		DialogID:    dialogID,
		Kind:        repositories.DialogEventKindMessage,
		Payload:     msg,
		TgMessageID: tgMessageID,
	})
}

// EnqueueRetry queues a /retry of the dialog's last exchange. While the dialog is
// working it returns ErrDialogBusy instead: the answer the user would retry isn't
// finished yet.
func (d *TurnDispatcher) EnqueueRetry(ctx context.Context, user models.User, dialogID, commandMsgID int64) error {
	if d.isActive(user.Id, dialogID) {
		return ErrDialogBusy
	}
	return d.Enqueue(ctx, repositories.NewDialogEvent{
		UserID:      user.Id,
		DialogID:    dialogID,
		Kind:        repositories.DialogEventKindRetry,
		Payload:     struct{}{},
		TgMessageID: commandMsgID,
	})
}

// Enqueue stores an event and pokes the dialog's worker. A duplicate Telegram message
// (see DialogEventRepo.Insert) isn't stored again but still pokes the worker. After
// Stop the event is still stored (Telegram has already acknowledged the update) and the
// next Start runs it.
func (d *TurnDispatcher) Enqueue(ctx context.Context, ev repositories.NewDialogEvent) error {
	inserted, err := d.events.Insert(ctx, ev)
	if err != nil {
		return err
	}
	if !inserted {
		slog.InfoContext(ctx, "Telegram message already queued; ignoring the duplicate",
			"user_id", ev.UserID, "dialog_id", ev.DialogID, "tg_message_id", ev.TgMessageID)
	}
	d.poke(conversationKey{userID: ev.UserID, dialogID: ev.DialogID})
	return nil
}

// CancelDialog cancels what the user has asked for so far in the dialog: queued
// messages and retries are discarded, and the chat or retry unit in progress is
// stopped. A cancelled chat turn stays in history, noted as interrupted. Reminders,
// queued or running, are left alone.
func (d *TurnDispatcher) CancelDialog(ctx context.Context, userID, dialogID int64) error {
	err := d.events.DiscardPendingUserRequests(ctx, userID, dialogID)
	d.mu.Lock()
	if s := d.active[conversationKey{userID: userID, dialogID: dialogID}]; s != nil && s.cancel != nil {
		s.cancel(errUserCancelled)
	}
	d.mu.Unlock()
	return err
}

// poke makes sure the dialog's worker looks at its queue: it marks a running worker
// dirty, or starts one.
func (d *TurnDispatcher) poke(key conversationKey) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	if s, ok := d.active[key]; ok {
		s.dirty = true
		return
	}
	s := &dialogState{}
	d.active[key] = s
	d.wg.Add(1)
	go d.run(key, s)
}

// run is the dialog's worker. It takes units until the queue is empty, then exits —
// unless it was poked meanwhile. The exit decision and leaving d.active happen under
// one lock, so a poke either marks this worker dirty in time or starts a new one.
func (d *TurnDispatcher) run(key conversationKey, s *dialogState) {
	defer d.wg.Done()
	for {
		for !d.isStopped() {
			// Loaded per unit, before taking it: a failure leaves the events queued,
			// and a /change_model applies from the next unit on.
			user, err := d.users.GetUser(key.userID)
			if err != nil {
				slog.Error("Failed to load user for dialog", "error", err, "user_id", key.userID, "dialog_id", key.dialogID)
				break
			}
			ctx, cancel := context.WithCancelCause(d.rootCtx)
			d.setCancel(s, cancel)
			work, err := d.next(d.rootCtx, key)
			if err == nil && work != nil {
				d.handle(ctx, key, s, user, work)
			}
			d.setCancel(s, nil)
			cancel(nil)
			if err != nil {
				if d.rootCtx.Err() == nil {
					// The events stay queued; the next poke or Start retries them.
					slog.Error("Failed to take next dialog event", "error", err, "user_id", key.userID, "dialog_id", key.dialogID)
				}
				break
			}
			if work == nil {
				break
			}
		}

		d.mu.Lock()
		if !s.dirty || d.stopped {
			delete(d.active, key)
			d.mu.Unlock()
			return
		}
		s.dirty = false
		d.mu.Unlock()
	}
}

// next claims the next unit of work in one transaction: the oldest pending event, plus
// the messages queued with it if it is a message. Nil means the queue is empty.
func (d *TurnDispatcher) next(ctx context.Context, key conversationKey) (*dialogWork, error) {
	var work *dialogWork
	err := d.db.WithTx(ctx, func(tx *sql.Tx) error {
		for {
			oldest, err := d.events.OldestPendingTx(tx, key.userID, key.dialogID)
			if err != nil || oldest == nil {
				return err
			}
			if oldest.Kind != repositories.DialogEventKindMessage {
				if err := d.events.MarkAttachedTx(tx, oldest.ID); err != nil {
					return err
				}
				work = &dialogWork{kind: oldest.Kind, event: *oldest}
				return nil
			}
			inputs, err := d.attachMessagesTx(tx, key)
			if err != nil {
				return err
			}
			if len(inputs) > 0 {
				work = &dialogWork{kind: oldest.Kind, inputs: inputs}
				return nil
			}
			// Every pending message was unreadable and got discarded; look again.
		}
	})
	if err != nil {
		return nil, err
	}
	return work, nil
}

// attachMessagesTx writes the dialog's pending messages (those queued before any other
// pending event) to the trace as user_msg events and marks them attached. A message
// whose payload can't be read is discarded rather than blocking the queue.
func (d *TurnDispatcher) attachMessagesTx(tx *sql.Tx, key conversationKey) ([]UserInput, error) {
	pending, err := d.events.ListPendingMessagesTx(tx, key.userID, key.dialogID, d.maxPending)
	if err != nil || len(pending) == 0 {
		return nil, err
	}
	msgs := make([]UserMsgBatchInput, 0, len(pending))
	inputs := make([]UserInput, 0, len(pending))
	for _, ev := range pending {
		msg, err := ev.Message()
		if err != nil {
			slog.Error("Discarding unreadable queued message", "error", err, "event_id", ev.ID)
			if err := d.events.MarkDiscardedTx(tx, ev.ID); err != nil {
				return nil, err
			}
			continue
		}
		if err := d.events.MarkAttachedTx(tx, ev.ID); err != nil {
			return nil, err
		}
		var tgMsgID int64
		if ev.TgMessageID != nil {
			tgMsgID = *ev.TgMessageID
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
		return nil, fmt.Errorf("attached trace ids mismatch: got %d want %d", len(traceIDs), len(inputs))
	}
	for i := range inputs {
		inputs[i].TraceID = traceIDs[i]
	}
	return inputs, nil
}

// handle runs one unit of work. ctx is the unit's context, which /cancel may already
// have cancelled while the unit was being taken; then a chat or retry unit is dropped
// (a chat turn noted as interrupted). Reminders ignore /cancel by design: a scheduled
// action, once started, runs to completion.
func (d *TurnDispatcher) handle(ctx context.Context, key conversationKey, s *dialogState, user models.User, work *dialogWork) {
	if work.kind == repositories.DialogEventKindReminder {
		d.setCancel(s, nil)
		ctx = d.rootCtx
	}
	ctx = logging.WithDialogUnit(ctx, key.userID, key.dialogID, work.event.ID)

	if errors.Is(context.Cause(ctx), errUserCancelled) {
		slog.InfoContext(ctx, "Dropping unit cancelled before it started", "kind", work.kind)
		if work.kind == repositories.DialogEventKindMessage {
			d.markInterrupted(ctx, key)
		}
		return
	}

	var err error
	switch work.kind {
	case repositories.DialogEventKindMessage:
		err = d.handleChat(ctx, key, user, work.inputs)
	case repositories.DialogEventKindReminder:
		err = d.reminders.HandleReminderEvent(ctx, user, work.event.Payload)
	case repositories.DialogEventKindRetry:
		var cmdMsgID int64
		if work.event.TgMessageID != nil {
			cmdMsgID = *work.event.TgMessageID
		}
		err = d.chat.Retry(ctx, user, key.dialogID, cmdMsgID)
	default:
		err = fmt.Errorf("unknown dialog event kind %q", work.kind)
	}
	if work.kind != repositories.DialogEventKindReminder && errors.Is(context.Cause(ctx), errUserCancelled) {
		d.markInterrupted(ctx, key)
	}
	if err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "Dialog unit failed", "error", err, "kind", work.kind)
	}
}

func (d *TurnDispatcher) handleChat(ctx context.Context, key conversationKey, user models.User, inputs []UserInput) error {
	mctx := TurnContext{UserID: key.userID, DialogID: key.dialogID, UserTraceID: inputs[0].TraceID}
	drain := func(ctx context.Context) ([]UserInput, error) {
		var drained []UserInput
		err := d.db.WithTx(ctx, func(tx *sql.Tx) error {
			var err error
			drained, err = d.attachMessagesTx(tx, key)
			return err
		})
		return drained, err
	}
	return d.chat.RunQueuedTurn(ctx, user, mctx, inputs, drain)
}

// markInterrupted records interruptedNote as the answer to a chat turn or retry the
// user cancelled, unless the turn had already saved its final answer (the cancel arrived
// while it was being delivered). The user's messages stay in history, as coding agents
// keep them after an interrupt; a tool call left without a result is paired with a
// stand-in on replay.
func (d *TurnDispatcher) markInterrupted(ctx context.Context, key conversationKey) {
	answered, err := d.trace.EndsWithAnswer(key.userID, key.dialogID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to check the cancelled turn", "error", err)
		return
	}
	if answered {
		return
	}
	mctx := TurnContext{UserID: key.userID, DialogID: key.dialogID}
	if _, err := d.trace.AppendModelMsg(mctx, interruptedNote, nil, "", 0); err != nil {
		slog.ErrorContext(ctx, "Failed to record the interrupted turn", "error", err)
	}
}

func (d *TurnDispatcher) setCancel(s *dialogState, cancel context.CancelCauseFunc) {
	d.mu.Lock()
	s.cancel = cancel
	d.mu.Unlock()
}

func (d *TurnDispatcher) isStopped() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopped
}

// isActive reports whether the dialog's worker is running.
func (d *TurnDispatcher) isActive(userID, dialogID int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.active[conversationKey{userID: userID, dialogID: dialogID}]
	return ok
}
