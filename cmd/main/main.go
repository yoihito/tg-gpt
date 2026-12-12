package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/joho/godotenv"

	tele "gopkg.in/telebot.v3"
	"vadimgribanov.com/tg-gpt/internal/config"
	"vadimgribanov.com/tg-gpt/internal/database"
	"vadimgribanov.com/tg-gpt/internal/delivery/tgbot"
	"vadimgribanov.com/tg-gpt/internal/middleware"
	"vadimgribanov.com/tg-gpt/internal/repositories"
	"vadimgribanov.com/tg-gpt/internal/services"
	"vadimgribanov.com/tg-gpt/internal/telegram_utils"
	"vadimgribanov.com/tg-gpt/pkg/logging"
)

func main() {
	ctx := context.Background()
	if err := logging.SetupLogger(ctx); err != nil {
		slog.ErrorContext(ctx, "Error setting up logger", "error", err)
		return
	}

	if err := godotenv.Load(); err != nil {
		slog.ErrorContext(ctx, "Error loading .env file", "error", err)
	}

	appConfig, err := config.LoadConfig()
	if err != nil {
		slog.ErrorContext(ctx, "Error loading config", "error", err)
		return
	}

	dbPath := os.Getenv("DATABASE_PATH")
	if dbPath == "" {
		dbPath = "data/tg-gpt.db"
	}

	db, err := database.NewDB(dbPath)
	if err != nil {
		slog.ErrorContext(ctx, "Error initializing database", "error", err)
		return
	}
	defer db.Close()

	if err := db.Migrate(); err != nil {
		slog.ErrorContext(ctx, "Error running database migrations", "error", err)
		return
	}

	userRepo := repositories.NewUserRepo(db)
	traceRepo := repositories.NewTraceRepo(db)
	prefRepo := repositories.NewPreferenceRepo(db)
	factRepo := repositories.NewFactRepo(db)
	episodeRepo := repositories.NewEpisodeRepo(db)
	reminderRepo := repositories.NewReminderRepo(db)
	dialogEventRepo := repositories.NewDialogEventRepo(db)

	allowedUserIDsStr := os.Getenv("ALLOWED_USER_ID")
	allowedUserIDs := make([]int64, 0)
	for _, idStr := range strings.Split(allowedUserIDsStr, ",") {
		id, err := strconv.ParseInt(idStr, 10, 0)
		if err != nil {
			slog.ErrorContext(ctx, "Error parsing allowed user ID", "error", err)
			return
		}
		allowedUserIDs = append(allowedUserIDs, id)
	}
	maxConcurrentRequests := appConfig.MaxConcurrentRequests
	rateLimiter := middleware.RateLimiter{MaxConcurrentRequests: maxConcurrentRequests}
	authenticator := middleware.UserAuthenticator{UserRepo: userRepo, AllowedUserIds: allowedUserIDs, AppConfig: *appConfig}

	llmClientProxy := services.NewClientProxyFromConfig(appConfig)

	embedder := services.NewEmbedder(llmClientProxy.OpenaiClient, appConfig.Memory.Embedding.Model)
	extractor := services.NewExtractor(llmClientProxy.OpenaiClient, appConfig.Memory.Extractor.Model)
	summarizer := services.NewSummarizer(llmClientProxy.OpenaiClient, appConfig.Memory.Extractor.Model)

	traceStore := services.NewTraceStore(traceRepo)
	retriever := services.NewRetriever(
		traceRepo, prefRepo, factRepo, episodeRepo, embedder,
		services.RetrievalConfig{
			FactsTopK:    appConfig.Memory.Retrieval.FactsTopK,
			EpisodesTopK: appConfig.Memory.Retrieval.EpisodesTopK,
		},
	)
	windowCompactor := services.NewWindowCompactor(
		traceRepo, summarizer,
		services.WindowCompactorConfig{
			LowWaterTokens:           appConfig.Memory.Retrieval.CompactionLowWaterTokens,
			HighWaterTokens:          appConfig.Memory.Retrieval.CompactionHighWaterTokens,
			ScheduledRunTargetTokens: appConfig.Memory.Retrieval.ScheduledCompactionTargetTokens,
		},
	)
	consolidator := services.NewMemoryConsolidator(
		prefRepo, factRepo, embedder, extractor,
		services.ConsolidationConfig{
			FactConfidenceMin:   appConfig.Memory.Thresholds.FactConfidenceMin,
			PrefConfidenceMin:   appConfig.Memory.Thresholds.PreferenceConfidenceMin,
			SemanticDedupCosine: appConfig.Memory.Thresholds.SemanticDedupCosine,
		},
	)
	episodeStore := services.NewEpisodeStore(
		traceRepo, episodeRepo, summarizer, embedder,
		services.EpisodeConfig{MinTurns: appConfig.Memory.Episode.MinTurns},
	)
	memoryPlugin := services.NewMemoryPlugin(traceStore, retriever)
	consolidationPlugin := services.NewConsolidationPlugin(consolidator)
	topicNamer := services.NewTopicNamer(llmClientProxy.OpenaiClient, appConfig.Memory.Extractor.Model)

	memoryService := services.NewMemoryService(prefRepo, consolidator, episodeStore)

	pref := tele.Settings{
		Token:  os.Getenv("TOKEN"),
		Poller: &tele.LongPoller{Timeout: 10 * time.Second},
	}

	b, err := tele.NewBot(pref)
	if err != nil {
		slog.ErrorContext(ctx, "Error creating bot", "error", err)
		return
	}

	topicNamingPlugin := services.NewTopicNamingPlugin(traceStore, topicNamer, b)

	reminderTools := services.NewReminderTools(reminderRepo, prefRepo)
	webSearchService := services.NewWebSearchService(os.Getenv("TAVILY_API_KEY"))
	textService := services.NewTextService(services.TextServiceDeps{
		Client:              llmClientProxy,
		UsersRepo:           userRepo,
		MemoryService:       memoryService,
		Trace:               traceStore,
		Episodes:            episodeStore,
		MemoryPlugin:        memoryPlugin,
		ConsolidationPlugin: consolidationPlugin,
		TopicNamingPlugin:   topicNamingPlugin,
		Compactor:           windowCompactor,
		ReminderTools:       reminderTools,
		WebSearchService:    webSearchService,
		DefaultModel:        appConfig.DefaultModel.ModelId,
		Replies:             telegram_utils.NewStreamerFactory(b),
	})
	voiceService := &services.VoiceService{
		Client: llmClientProxy.OpenaiClient,
	}
	reminderFirer := services.NewReminderFirer(reminderRepo, userRepo, prefRepo, traceStore, b, textService)
	turnDispatcher := services.NewTurnDispatcher(db, dialogEventRepo, traceStore, textService, reminderFirer, userRepo)
	reminderScheduler := services.NewReminderScheduler(reminderRepo, turnDispatcher)

	b.Use(func(next tele.HandlerFunc) tele.HandlerFunc {
		return func(c tele.Context) error {
			c.Set("requestContext", logging.WithRequest(ctx, uuid.New().String(), c.Sender().ID))
			return next(c)
		}
	})
	b.Use(middleware.Logger())
	b.Use(authenticator.Middleware())

	err = b.SetCommands([]tele.Command{
		{Text: "/retry", Description: "Retry the last message"},
		{Text: "/current_model", Description: "Currently selected model"},
		{Text: "/change_model", Description: "Change the model"},
		{Text: "/cancel", Description: "Cancel the current request"},
	})
	if err != nil {
		slog.ErrorContext(ctx, "Error setting commands", "error", err)
		return
	}

	tgbot.RegisterHandlers(
		b,
		&rateLimiter,
		voiceService,
		turnDispatcher,
		userRepo,
		episodeStore,
		llmClientProxy,
	)

	// SIGINT/SIGTERM stops the bot's poller, which returns b.Start() below and runs the
	// deferred shutdown: scheduler first, then the dispatcher, then the database. Its own
	// name, not ctx: the request middleware above derives every update's context from
	// ctx, and an update still being handled at shutdown must not be cancelled.
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Started before the scheduler, stopped after it (defers run in reverse), so the
	// scheduler never queues reminders on a stopped dispatcher.
	if err := turnDispatcher.Start(ctx); err != nil {
		slog.ErrorContext(ctx, "Error starting turn dispatcher", "error", err)
		return
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := turnDispatcher.Stop(stopCtx); err != nil {
			slog.ErrorContext(ctx, "Error stopping turn dispatcher", "error", err)
		}
	}()

	if err := reminderScheduler.StartScheduler(sigCtx); err != nil {
		slog.ErrorContext(ctx, "Error starting reminder scheduler", "error", err)
		return
	}
	defer func() {
		if err := reminderScheduler.StopScheduler(ctx); err != nil {
			slog.ErrorContext(ctx, "Error stopping reminder scheduler", "error", err)
		}
	}()

	go func() {
		<-sigCtx.Done()
		slog.Info("Shutting down")
		b.Stop()
	}()

	slog.InfoContext(ctx, "Listening...")
	b.Start()
}

// shutdownTimeout bounds how long shutdown waits for in-flight dialog work to stop.
const shutdownTimeout = 30 * time.Second
