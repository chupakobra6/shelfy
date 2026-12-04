package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/igor/shelfy/internal/bot"
	copycat "github.com/igor/shelfy/internal/copy"
	"github.com/igor/shelfy/internal/dispatcher"
	"github.com/igor/shelfy/internal/domain"
	"github.com/igor/shelfy/internal/jobs"
	"github.com/igor/shelfy/internal/observability"
	"github.com/igor/shelfy/internal/storage/postgres"
	"github.com/igor/shelfy/internal/telegram"
	"github.com/jackc/pgx/v5/pgconn"
)

type ingestPollStore struct {
	bot.BotStore
	preflight func(string) error
	enqueue   func(context.Context, jobs.IngestPayload, *string) error
	failed    []string
}

func (s *ingestPollStore) UpdateIngestStatus(_ context.Context, traceID, status, _ string) error {
	if status != "failed" {
		return errors.New("unexpected ingest status: " + status)
	}
	s.failed = append(s.failed, traceID)
	return nil
}

func (s *ingestPollStore) FindEditableDraft(context.Context, int64) (domain.DraftSession, bool, error) {
	return domain.DraftSession{}, false, s.check("find_editable_draft")
}

func (s *ingestPollStore) GetUserSettings(context.Context, int64) (postgres.UserSettings, error) {
	return postgres.UserSettings{UserID: 42, ChatID: 42}, s.check("ensure_user_settings")
}

func (s *ingestPollStore) SaveIngestEvent(context.Context, string, int64, int64, int64, domain.MessageKind, string, string, map[string]any) error {
	return s.check("save_ingest_event")
}

func (s *ingestPollStore) check(operation string) error {
	if s.preflight == nil {
		return nil
	}
	return s.preflight(operation)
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
	sent  int64
	edits []telegram.EditMessageTextRequest
}

func (tg *ingestPollTelegram) EditMessageText(_ context.Context, request telegram.EditMessageTextRequest) error {
	tg.edits = append(tg.edits, request)
	return nil
}

func (tg *ingestPollTelegram) SendMessage(context.Context, telegram.SendMessageRequest) (telegram.Message, error) {
	tg.sent++
	return telegram.Message{MessageID: 69 + tg.sent}, nil
}

func runIngestPoll(ctx context.Context, logger *slog.Logger, service *bot.Service,
	poll func(context.Context, int64, int) ([]telegram.Update, error),
) {
	mailboxes := dispatcher.New(32, time.Minute)
	defer mailboxes.Shutdown(context.Background())
	pollUpdates(ctx, logger, 25, poll, func(offset int64, updates []telegram.Update) (int64, error) {
		return dispatchNewUpdates(ctx, logger, offset, updates, mailboxes,
			func(update telegram.Update) context.Context {
				return observability.WithTraceID(ctx, strconv.FormatInt(update.UpdateID, 10))
			},
			func(ctx context.Context, update telegram.Update) { handleUpdate(ctx, logger, service, update) })
	})
}

func TestPollReportsRejectedIngestAndContinues(t *testing.T) {
	catalog, err := copycat.Load("../../assets/copy/runtime.ru.yaml")
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		tg := &ingestPollTelegram{}
		var attempts, offsets []int64
		store := &ingestPollStore{enqueue: func(_ context.Context, payload jobs.IngestPayload, _ *string) error {
			attempts = append(attempts, payload.MessageID)
			if payload.MessageID == 55 {
				return &pgconn.PgError{Code: "23514", Message: "synthetic job rejected"}
			}
			return nil
		}}
		poll := func(_ context.Context, offset int64, _ int) ([]telegram.Update, error) {
			offsets = append(offsets, offset)
			if len(offsets) == 1 {
				return []telegram.Update{voiceUpdate(3, 55), voiceUpdate(4, 56)}, nil
			}
			return nil, context.Canceled
		}
		service := bot.NewService(store, tg, catalog, logger, "Europe/Moscow", "09:00", nil)
		runIngestPoll(ctx, logger, service, poll)
		if !slices.Equal(offsets, []int64{0, 5}) || !slices.Equal(attempts, []int64{55, 56}) {
			t.Errorf("getUpdates offsets=%v, enqueue attempts=%v, want [0 5], [55 56]", offsets, attempts)
		}
		if !slices.Equal(store.failed, []string{"3"}) {
			t.Errorf("failed ingest traces = %v, want [3]", store.failed)
		}
		if tg.sent != 2 || len(tg.edits) != 1 || tg.edits[0].MessageID != 70 || tg.edits[0].ChatID != 42 ||
			tg.edits[0].Text != "⚠️ Не получилось принять сообщение. Попробуй отправить его ещё раз." {
			t.Errorf("processing feedback sent=%d, edited=%+v", tg.sent, tg.edits)
		}
	})
}

func voiceUpdate(updateID, messageID int64) telegram.Update {
	return telegram.Update{UpdateID: updateID, Message: &telegram.Message{
		MessageID: messageID, From: &telegram.User{ID: 42}, Chat: telegram.Chat{ID: 42, Type: "private"},
		Voice: &telegram.Voice{FileID: "synthetic-voice"},
	}}
}

func TestPollResumesInterruptedIngestBeforeConfirming(t *testing.T) {
	catalog, err := copycat.Load("../../assets/copy/runtime.ru.yaml")
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	synctest.Test(t, func(t *testing.T) {
		pending := []telegram.Update{voiceUpdate(3, 55)}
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
			service := bot.NewService(store, tg, catalog, logger, "Europe/Moscow", "09:00", nil)
			done := make(chan struct{})
			go func() {
				defer close(done)
				runIngestPoll(ctx, logger, service, poll)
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
				return io.ErrUnexpectedEOF // The insert committed, then the connection closed before the reply.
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

func TestPollRetriesTransientIngestPreflight(t *testing.T) {
	catalog, err := copycat.Load("../../assets/copy/runtime.ru.yaml")
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tests := []struct {
		operation string
		errorCode string
		wantJobs  []int64
	}{
		{"find_editable_draft", "08006", []int64{55, 56}},
		{"ensure_user_settings", "57P03", []int64{55, 56}},
		{"save_ingest_event", "40001", []int64{55, 56}},
		{"save_ingest_event", "23514", []int64{56}},
	}
	for _, tt := range tests {
		t.Run(tt.operation+"/"+tt.errorCode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tg := &ingestPollTelegram{}
				var enqueued, offsets []int64
				attempts := 0
				store := &ingestPollStore{
					preflight: func(operation string) error {
						if operation == tt.operation {
							attempts++
							if attempts == 1 {
								return &pgconn.PgError{Code: tt.errorCode, Message: "synthetic preflight error"}
							}
						}
						return nil
					},
					enqueue: func(_ context.Context, payload jobs.IngestPayload, _ *string) error {
						enqueued = append(enqueued, payload.MessageID)
						return nil
					},
				}
				poll := func(_ context.Context, offset int64, _ int) ([]telegram.Update, error) {
					offsets = append(offsets, offset)
					if len(offsets) == 1 {
						return []telegram.Update{voiceUpdate(3, 55), voiceUpdate(4, 56)}, nil
					}
					return nil, context.Canceled
				}
				service := bot.NewService(store, tg, catalog, logger, "Europe/Moscow", "09:00", nil)
				runIngestPoll(t.Context(), logger, service, poll)
				if len(tt.wantJobs) == 2 && attempts != 3 {
					t.Errorf("poll discarded a message after %s failed: attempts=%d, enqueued=%v", tt.operation, attempts, enqueued)
				}
				if !slices.Equal(offsets, []int64{0, 5}) || !slices.Equal(enqueued, tt.wantJobs) || tg.sent != int64(len(tt.wantJobs)) {
					t.Fatalf("getUpdates offsets=%v, enqueued=%v, feedback=%d, want [0 5], %v, %d",
						offsets, enqueued, tg.sent, tt.wantJobs, len(tt.wantJobs))
				}
			})
		})
	}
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

func TestPollResetsOffsetBeforeNewTelegramSequence(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		mailboxes := dispatcher.New(32, time.Minute)
		defer mailboxes.Shutdown(ctx)

		var offsets, dispatched []int64
		poll := func(_ context.Context, offset int64, _ int) ([]telegram.Update, error) {
			offsets = append(offsets, offset)
			switch len(offsets) {
			case 1:
				return []telegram.Update{{UpdateID: 300}}, nil
			case 2:
				time.Sleep(23 * time.Hour)
				return []telegram.Update{{UpdateID: 300}}, nil
			case 3:
				time.Sleep(time.Hour)
				return nil, nil
			case 4:
				time.Sleep(6 * 24 * time.Hour)
				// The server would confirm and drop this new update at the old offset.
				if offset <= 7 {
					return []telegram.Update{{UpdateID: 7}}, nil
				}
				return nil, nil
			default:
				return nil, context.Canceled
			}
		}
		pollUpdates(ctx, logger, 25, poll, func(offset int64, updates []telegram.Update) (int64, error) {
			return dispatchNewUpdates(ctx, logger, offset, updates, mailboxes, func(update telegram.Update) context.Context {
				dispatched = append(dispatched, update.UpdateID)
				return ctx
			}, func(context.Context, telegram.Update) {})
		})
		if !slices.Equal(offsets, []int64{0, 301, 301, 0, 8}) || !slices.Equal(dispatched, []int64{300, 7}) {
			t.Fatalf("getUpdates offsets = %v, dispatched IDs = %v", offsets, dispatched)
		}
	})
}
