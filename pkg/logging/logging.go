package logging

import (
	"context"
	"fmt"
	"log/slog"
	"os"
)

// contextKey is the type of the context keys ContextHandler reads, so no other package's
// context values can collide with them.
type contextKey string

const (
	requestIDKey contextKey = "request_id"
	userIDKey    contextKey = "user_id"
	tgUserIDKey  contextKey = "tg_user_id"
	dialogIDKey  contextKey = "dialog_id"
	eventIDKey   contextKey = "event_id"
)

// WithRequest tags ctx with a Telegram update's request ID and sender.
func WithRequest(ctx context.Context, requestID string, tgUserID int64) context.Context {
	ctx = context.WithValue(ctx, requestIDKey, requestID)
	return context.WithValue(ctx, tgUserIDKey, tgUserID)
}

// WithUser tags ctx with the authenticated user's ID.
func WithUser(ctx context.Context, userID int64) context.Context {
	return context.WithValue(ctx, userIDKey, userID)
}

// WithDialogUnit tags ctx with the user and dialog a unit of work runs for, and the
// queued event it handles (0 for a chat turn, which can cover several messages).
func WithDialogUnit(ctx context.Context, userID, dialogID, eventID int64) context.Context {
	ctx = context.WithValue(ctx, userIDKey, userID)
	ctx = context.WithValue(ctx, dialogIDKey, dialogID)
	if eventID != 0 {
		ctx = context.WithValue(ctx, eventIDKey, eventID)
	}
	return ctx
}

type ContextHandler struct {
	slog.Handler
}

func (h *ContextHandler) Handle(ctx context.Context, r slog.Record) error {
	if requestID, ok := ctx.Value(requestIDKey).(string); ok {
		r.AddAttrs(slog.String("request_id", requestID))
	}
	for _, key := range []contextKey{userIDKey, tgUserIDKey, dialogIDKey, eventIDKey} {
		if v, ok := ctx.Value(key).(int64); ok {
			r.AddAttrs(slog.String(string(key), fmt.Sprintf("%d", v)))
		}
	}
	return h.Handler.Handle(ctx, r)
}

func SetupLogger(ctx context.Context) error {
	logLevel := slog.LevelInfo
	if os.Getenv("LOG_LEVEL") != "" {
		err := logLevel.UnmarshalText([]byte(os.Getenv("LOG_LEVEL")))
		if err != nil {
			slog.ErrorContext(ctx, "Error parsing log level", "error", err)
			return err
		}
	}
	logger := slog.New(&ContextHandler{slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: &logLevel, AddSource: true})})
	slog.SetDefault(logger)
	return nil
}
