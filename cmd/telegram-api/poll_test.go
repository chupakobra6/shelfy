package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/igor/shelfy/internal/bot"
	copycat "github.com/igor/shelfy/internal/copy"
	"github.com/igor/shelfy/internal/dispatcher"
	"github.com/igor/shelfy/internal/domain"
	"github.com/igor/shelfy/internal/jobs"
	"github.com/igor/shelfy/internal/storage/postgres"
	"github.com/igor/shelfy/internal/telegram"
)

type ingestPollStore struct {
	bot.BotStore
	enqueue func(context.Context, jobs.IngestPayload, *string) error
}

func (s *ingestPollStore) FindEditableDraft(context.Context, int64) (domain.DraftSession, bool, error) {
	return domain.DraftSession{}, false, nil
}

func (s *ingestPollStore) GetUserSettings(context.Context, int64) (postgres.UserSettings, error) {
	return postgres.UserSettings{UserID: 42, ChatID: 42}, nil
}

func (s *ingestPollStore) SaveIngestEvent(context.Context, string, int64, int64, int64, domain.MessageKind, string, string, map[string]any) error {
	return nil
}

func (s *ingestPollStore) CurrentNow(_ context.Context, now time.Time) (time.Time, error) {
	return now, nil
}

func (s *ingestPollStore) EnqueueJob(ctx context.Context, _, jobType string, payload any, _ time.Time, key *string) error {
	if jobType == domain.JobTypeDeleteMessages {
		return nil
	}
	if jobType != domain.JobTypeIngestAudio {
		return errors.New("unexpected job type: " + jobType)
	}
	return s.enqueue(ctx, payload.(jobs.IngestPayload), key)
}

type ingestPollTelegram struct {
	bot.TelegramAPI
	sent int64
}

func (tg *ingestPollTelegram) SendMessage(context.Context, telegram.SendMessageRequest) (telegram.Message, error) {
	tg.sent++
	return telegram.Message{MessageID: 69 + tg.sent}, nil
}

func TestPollResumesInterruptedIngestBeforeConfirming(t *testing.T) {
	catalog, err := copycat.Load("../../assets/copy/runtime.ru.yaml")
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	synctest.Test(t, func(t *testing.T) {
		pending := []telegram.Update{{UpdateID: 3, Message: &telegram.Message{
			MessageID: 55, From: &telegram.User{ID: 42}, Chat: telegram.Chat{ID: 42, Type: "private"},
			Voice: &telegram.Voice{FileID: "synthetic-voice"},
		}}}
		pollOffsets := make(chan int64, 4)
		poll := func(ctx context.Context, offset int64, _ int) ([]telegram.Update, error) {
			for len(pending) > 0 && pending[0].UpdateID < offset {
				pending = pending[1:]
			}
			pollOffsets <- offset
			if len(pending) != 0 {
				return pending, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		var offsets []int64
		checkOffsets := func(want ...int64) {
			t.Helper()
			for len(pollOffsets) != 0 {
				offsets = append(offsets, <-pollOffsets)
			}
			if !slices.Equal(offsets, want) {
				t.Fatalf("getUpdates offsets = %v, want %v", offsets, want)
			}
		}
		tg := &ingestPollTelegram{}
		start := func(store *ingestPollStore) func() {
			ctx, cancel := context.WithCancel(t.Context())
			mailboxes := dispatcher.New(32, time.Minute)
			service := bot.NewService(store, tg, catalog, logger, "Europe/Moscow", "09:00", nil)
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer mailboxes.Shutdown(context.Background())
				pollUpdates(ctx, logger, 25, poll, func(offset int64, updates []telegram.Update) (int64, error) {
					return dispatchNewUpdates(ctx, logger, offset, updates, mailboxes,
						func(telegram.Update) context.Context { return ctx },
						func(ctx context.Context, update telegram.Update) { handleUpdate(ctx, logger, service, update) })
				})
			}()
			return func() {
				cancel()
				<-done
			}
		}

		entered, rejected := false, false
		stop := start(&ingestPollStore{enqueue: func(ctx context.Context, _ jobs.IngestPayload, _ *string) error {
			entered = true
			<-ctx.Done()
			rejected = true
			return ctx.Err()
		}})
		defer stop()
		synctest.Wait()
		if !entered {
			t.Fatal("bot did not attempt the durable voice enqueue")
		}
		checkOffsets(0)
		stop()
		if !rejected || len(pending) != 1 {
			t.Fatalf("restart cannot recover interrupted enqueue, rejected=%t, pending=%v", rejected, pending)
		}

		sentBeforeRestart := tg.sent
		var attemptedKeys []string
		var stored jobs.IngestPayload
		stop = start(&ingestPollStore{enqueue: func(_ context.Context, payload jobs.IngestPayload, key *string) error {
			if key == nil {
				t.Error("voice enqueue has no idempotency key")
				return nil
			}
			attemptedKeys = append(attemptedKeys, *key)
			if stored.MessageID == 0 {
				stored = payload
				return errors.New("synthetic: enqueue committed but acknowledgment was lost")
			}
			return nil
		}})
		defer stop()
		synctest.Wait()
		checkOffsets(0, 0)
		time.Sleep(2 * time.Second) // synthetic clock
		synctest.Wait()
		checkOffsets(0, 0, 4)
		if len(pending) != 0 {
			t.Fatalf("successful retry left pending updates %v", pending)
		}
		if !slices.Equal(attemptedKeys, []string{"telegram-ingest:42:55", "telegram-ingest:42:55"}) {
			t.Fatalf("enqueue attempts used keys %v", attemptedKeys)
		}
		if tg.sent != sentBeforeRestart+1 || stored.FeedbackMessageID != 69+tg.sent || stored.FileID != "synthetic-voice" {
			t.Fatalf("retry changed feedback or ingest payload, sent=%d after restart and stored=%+v", tg.sent-sentBeforeRestart, stored)
		}
	})
}

func TestDispatchNewUpdatesKeepsMailboxOrderWhileWaiting(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		mailboxes := dispatcher.New(32, time.Minute)
		defer mailboxes.Shutdown(t.Context())
		release := make(chan struct{})
		defer close(release)
		callback := func(updateID, userID int64) telegram.Update {
			return telegram.Update{UpdateID: updateID, CallbackQuery: &telegram.CallbackQuery{From: telegram.User{ID: userID}}}
		}
		updates := []telegram.Update{callback(3, 42), callback(4, 42), callback(5, 43)}
		handled := make(chan int64, len(updates))
		result := make(chan int64, 1)
		go func() {
			offset, err := dispatchNewUpdates(ctx, logger, 0, updates, mailboxes,
				func(telegram.Update) context.Context { return ctx }, func(_ context.Context, update telegram.Update) {
					if update.UpdateID == 3 {
						<-release
					}
					handled <- update.UpdateID
				})
			if err != nil {
				t.Error(err)
			}
			result <- offset
		}()
		synctest.Wait()
		if len(handled) != 1 || <-handled != 5 || len(result) != 0 {
			t.Fatalf("independent mailbox or pending offset did not behave as expected")
		}
		release <- struct{}{}
		synctest.Wait()
		if len(handled) != 2 || <-handled != 3 || <-handled != 4 || len(result) != 1 || <-result != 6 {
			t.Fatal("batch did not finish in mailbox order with offset 6")
		}
	})
}
