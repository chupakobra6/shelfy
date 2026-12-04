package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/igor/shelfy/internal/bootstrap"
	"github.com/igor/shelfy/internal/bot"
	"github.com/igor/shelfy/internal/dispatcher"
	"github.com/igor/shelfy/internal/ingest"
	"github.com/igor/shelfy/internal/observability"
	"github.com/igor/shelfy/internal/telegram"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runtime, err := bootstrap.Load(ctx, true)
	if err != nil {
		return err
	}
	defer runtime.Close()
	tg := telegram.NewClient(runtime.Config.BotToken, runtime.Logger)
	registerBotCommands(ctx, tg, runtime.Logger)
	fastText := ingest.NewService(
		runtime.Store,
		tg,
		runtime.Copy,
		runtime.Logger,
		runtime.Config.TmpDir,
		runtime.Config.OllamaBaseURL,
		runtime.Config.OllamaModel,
		runtime.Config.VoskCommand,
		runtime.Config.VoskModelPath,
		runtime.Config.VoskGrammarPath,
	)
	service := bot.NewService(runtime.Store, tg, runtime.Copy, runtime.Logger, runtime.Config.DefaultTimezone, runtime.Config.DigestLocalTime, fastText)
	updateDispatcher := dispatcher.New(32, 5*time.Minute)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := updateDispatcher.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.Canceled) {
			runtime.Logger.WarnContext(context.Background(), "update_dispatcher_shutdown_failed", "error", err)
		}
	}()

	prepare := func(update telegram.Update) context.Context {
		updateCtx := observability.EnsureTraceID(ctx)
		updateCtx = observability.WithUpdateID(updateCtx, update.UpdateID)
		if update.Message != nil && update.Message.From != nil {
			updateCtx = observability.WithUserID(updateCtx, update.Message.From.ID)
		}
		if update.CallbackQuery != nil {
			updateCtx = observability.WithUserID(updateCtx, update.CallbackQuery.From.ID)
		}
		tg.LogIncomingUpdate(updateCtx, update)
		if update.CallbackQuery != nil {
			if err := tg.AnswerCallbackQuery(updateCtx, telegram.AnswerCallbackQueryRequest{
				CallbackQueryID: update.CallbackQuery.ID,
			}); err != nil {
				runtime.Logger.WarnContext(updateCtx, "answer_callback_failed", "update_id", update.UpdateID, "error", err)
			}
		}
		return updateCtx
	}
	handle := func(jobCtx context.Context, update telegram.Update) {
		handleUpdate(jobCtx, runtime.Logger, service, update)
	}
	pollUpdates(ctx, runtime.Logger, runtime.Config.PollTimeoutSeconds, tg.PollUpdates, func(offset int64, updates []telegram.Update) (int64, error) {
		return dispatchNewUpdates(ctx, runtime.Logger, offset, updates, updateDispatcher, prepare, handle)
	})
	return nil
}

// Telegram retains unconfirmed updates for at most a day, but can change the ID sequence after a week.
const telegramOffsetIdleLimit = 24 * time.Hour

func pollUpdates(ctx context.Context, logger *slog.Logger, timeout int,
	poll func(context.Context, int64, int) ([]telegram.Update, error),
	dispatch func(int64, []telegram.Update) (int64, error),
) {
	var offset int64
	var offsetAdvancedAt time.Time
	var pollErrorStreak int
	for {
		if offset != 0 && time.Since(offsetAdvancedAt) >= telegramOffsetIdleLimit {
			logger.DebugContext(ctx, "poll_offset_expired", "previous_offset", offset)
			offset = 0
		}
		updates, err := poll(ctx, offset, timeout)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			pollErrorStreak++
			logPollError(logger, ctx, err, pollErrorStreak)
			select {
			case <-time.After(pollRetryDelay(pollErrorStreak)):
			case <-ctx.Done():
				return
			}
			continue
		}
		pollErrorStreak = 0
		if len(updates) > 0 {
			logger.InfoContext(ctx, "telegram.poll_batch_received",
				"update_count", len(updates),
				"first_update_id", updates[0].UpdateID,
				"last_update_id", updates[len(updates)-1].UpdateID,
			)
		}
		nextOffset, err := dispatch(offset, updates)
		if err != nil {
			return
		}
		if nextOffset != offset {
			offset = nextOffset
			offsetAdvancedAt = time.Now()
		}
	}
}

func dispatchNewUpdates(ctx context.Context, logger *slog.Logger, offset int64, updates []telegram.Update, mailboxes *dispatcher.Dispatcher,
	prepare func(telegram.Update) context.Context, handle func(context.Context, telegram.Update),
) (int64, error) {
	completed := make(chan struct{}, len(updates))
	nextOffset := offset
	pending := 0
	for _, update := range updates {
		if update.UpdateID < nextOffset {
			logger.DebugContext(ctx, "telegram.stale_update_ignored",
				"update_id", update.UpdateID,
				"offset", nextOffset,
			)
			continue
		}
		if err := ctx.Err(); err != nil {
			return offset, err
		}
		if err := mailboxes.Submit(prepare(update), updateMailboxKey(update), func(jobCtx context.Context) {
			defer func() { completed <- struct{}{} }()
			if jobCtx.Err() == nil {
				handle(jobCtx, update)
			}
		}); err != nil {
			return offset, err
		}
		nextOffset = update.UpdateID + 1
		pending++
	}
	// Telegram confirms all lower IDs on the next poll. A mailbox submission alone is in memory.
	for range pending {
		select {
		case <-ctx.Done():
			return offset, ctx.Err()
		case <-completed:
		}
	}
	if err := ctx.Err(); err != nil {
		return offset, err
	}
	return nextOffset, nil
}

func handleUpdate(ctx context.Context, logger *slog.Logger, service *bot.Service, update telegram.Update) {
	if update.Message != nil && update.Message.From != nil {
		switch {
		case isTelegramCommand(update.Message.Text, "/start"):
			if err := service.HandleStart(ctx, update.Message.From.ID, update.Message.Chat.ID, update.Message.MessageID); err != nil {
				logger.ErrorContext(ctx, "handle_start_failed", "update_id", update.UpdateID, "error", err)
			}
			return
		case isTelegramCommand(update.Message.Text, "/dashboard"):
			if err := service.HandleDashboardCommand(ctx, update.Message.From.ID, update.Message.Chat.ID, update.Message.MessageID); err != nil {
				logger.ErrorContext(ctx, "handle_dashboard_command_failed", "update_id", update.UpdateID, "error", err)
			}
			return
		}
	}
	if update.Message != nil {
		if err := service.HandleMessage(ctx, *update.Message); err != nil {
			logger.ErrorContext(ctx, "handle_message_failed", "update_id", update.UpdateID, "error", err)
		}
		return
	}
	if update.CallbackQuery != nil {
		if err := service.HandleCallback(ctx, *update.CallbackQuery); err != nil {
			logger.ErrorContext(ctx, "handle_callback_failed", "update_id", update.UpdateID, "error", err)
		}
	}
}

func registerBotCommands(ctx context.Context, tg *telegram.Client, logger *slog.Logger) {
	if err := tg.SetMyCommands(ctx, []telegram.BotCommand{
		{
			Command:     "dashboard",
			Description: "Восстановить или обновить дашборд",
		},
	}); err != nil {
		logger.WarnContext(ctx, "register_bot_commands_failed", "error", err)
	}
}

func isTelegramCommand(text, command string) bool {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return false
	}
	token := strings.SplitN(fields[0], "@", 2)[0]
	return token == command
}

func logPollError(logger *slog.Logger, ctx context.Context, err error, streak int) {
	attrs := []any{"error", err, "streak", streak}
	if telegram.IsTransientPollError(err) {
		if streak == 1 || streak%10 == 0 {
			logger.WarnContext(ctx, "poll_updates_transient_failure", attrs...)
			return
		}
		logger.DebugContext(ctx, "poll_updates_transient_failure", attrs...)
		return
	}
	if streak == 1 || streak%5 == 0 {
		logger.ErrorContext(ctx, "poll_updates_failed", attrs...)
		return
	}
	logger.DebugContext(ctx, "poll_updates_failed", attrs...)
}

func pollRetryDelay(streak int) time.Duration {
	switch {
	case streak <= 1:
		return time.Second
	case streak <= 5:
		return 2 * time.Second
	case streak <= 15:
		return 5 * time.Second
	default:
		return 15 * time.Second
	}
}

func updateMailboxKey(update telegram.Update) string {
	if update.CallbackQuery != nil {
		return strconv.FormatInt(update.CallbackQuery.From.ID, 10)
	}
	if update.Message != nil {
		if update.Message.From != nil {
			return strconv.FormatInt(update.Message.From.ID, 10)
		}
		return fmt.Sprintf("chat:%d", update.Message.Chat.ID)
	}
	return fmt.Sprintf("update:%d", update.UpdateID)
}
