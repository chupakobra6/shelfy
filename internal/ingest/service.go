package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	copycat "github.com/igor/shelfy/internal/copy"
	"github.com/igor/shelfy/internal/domain"
	"github.com/igor/shelfy/internal/jobs"
	"github.com/igor/shelfy/internal/observability"
	"github.com/igor/shelfy/internal/storage/postgres"
	"github.com/igor/shelfy/internal/telegram"
	"github.com/igor/shelfy/internal/ui"
)

type Service struct {
	store           *postgres.Store
	tg              *telegram.Client
	ui              *ui.Renderer
	logger          *slog.Logger
	tmpDir          string
	ollamaBaseURL   string
	ollamaModel     string
	voskCommand     string
	voskModelPath   string
	voskGrammarPath string
}

func NewService(store *postgres.Store, tg *telegram.Client, copy *copycat.Loader, logger *slog.Logger, tmpDir, ollamaBaseURL, ollamaModel, voskCommand, voskModelPath, voskGrammarPath string) *Service {
	return &Service{
		store:           store,
		tg:              tg,
		ui:              ui.New(copy),
		logger:          logger,
		tmpDir:          tmpDir,
		ollamaBaseURL:   strings.TrimRight(ollamaBaseURL, "/"),
		ollamaModel:     ollamaModel,
		voskCommand:     voskCommand,
		voskModelPath:   voskModelPath,
		voskGrammarPath: voskGrammarPath,
	}
}

func (s *Service) AllowedTypes() []string {
	return []string{domain.JobTypeIngestText, domain.JobTypeIngestAudio, domain.JobTypeCleanDraft}
}

func (s *Service) currentNow(ctx context.Context) (time.Time, error) {
	return s.store.CurrentNow(ctx, time.Now().UTC())
}

func (s *Service) currentLocalNow(ctx context.Context, userID int64) (time.Time, error) {
	now, err := s.currentNow(ctx)
	if err != nil {
		return time.Time{}, err
	}
	return s.localizeNowForUser(ctx, userID, now)
}

func (s *Service) localizeNowForUser(ctx context.Context, userID int64, now time.Time) (time.Time, error) {
	settings, err := s.store.GetUserSettings(ctx, userID)
	if err != nil {
		return time.Time{}, err
	}
	return domain.LocalizeTime(now, settings.Timezone), nil
}

func (s *Service) TryHandleTextFast(ctx context.Context, payload jobs.IngestPayload) (bool, error) {
	if payload.Kind != domain.MessageKindText {
		return false, nil
	}
	localNow, err := s.currentLocalNow(ctx, payload.UserID)
	if err != nil {
		return false, err
	}
	result, err := buildInitialDraft(payload.Text, localNow)
	if err != nil {
		return false, nil
	}
	s.logger.InfoContext(ctx, "fast_text_path_accepted", observability.LogAttrs(ctx,
		"has_name", result.Draft.Name != "",
		"has_expiry", result.Draft.ExpiresOn != nil,
		"source", result.Draft.Source,
		"confidence", result.Draft.Confidence,
	)...)
	draft, err := s.persistReadyDraft(ctx, payload, result)
	if err != nil {
		return false, err
	}
	if err := s.finishFastTextCleaner(ctx, payload, draft, result.Trace.NormalizedInput); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Service) ResumeTextFast(ctx context.Context, draft domain.DraftSession) error {
	ctx = observability.WithTraceID(ctx, draft.TraceID)
	ctx = observability.WithDraftID(ctx, draft.ID)
	s.logger.InfoContext(ctx, "fast_text_replay", observability.LogAttrs(ctx,
		"status", draft.Status,
		"has_card", draft.DraftMessageID != nil,
	)...)
	if draft.Status != domain.DraftStatusReady || !draft.CleanerPending() {
		return nil
	}
	if draft.DraftMessageID == nil {
		if err := s.publishDraftCard(ctx, draft.ID); err != nil {
			return err
		}
	}
	payload := jobs.IngestPayload{
		TraceID: draft.TraceID,
		UserID:  draft.UserID,
		ChatID:  draft.ChatID,
		Kind:    draft.SourceKind,
	}
	if err := s.finishDraftReady(ctx, payload, "draft created"); err != nil {
		return err
	}
	normalizedInput, _ := draft.DraftPayload[domain.DraftPayloadKeyNormalizedInput].(string)
	return s.finishFastTextCleaner(ctx, payload, draft, normalizedInput)
}

func (s *Service) finishFastTextCleaner(ctx context.Context, payload jobs.IngestPayload, draft domain.DraftSession, normalizedInput string) error {
	ctx = observability.WithDraftID(ctx, draft.ID)
	err := s.retryFastCleanerStore(ctx, "enqueue", func() error {
		return s.enqueueBackgroundCleaner(ctx, payload, draft, normalizedInput)
	})
	if err == nil || ctx.Err() != nil {
		return err
	}
	s.logger.WarnContext(ctx, "fast_text_cleaner_enqueue_rejected", observability.LogAttrs(ctx,
		"source_message_id", ptrValue(draft.SourceMessageID),
		"error", err,
	)...)

	var current domain.DraftSession
	var ready bool
	if err := s.retryFastCleanerStore(ctx, "disable", func() error {
		var updateErr error
		current, ready, updateErr = s.store.DisableDraftCleanerIfReady(ctx, draft.ID)
		return updateErr
	}); err != nil || !ready {
		return err
	}
	if current.DraftMessageID == nil {
		return nil
	}
	text, markup, err := s.ui.DraftCard(current)
	if err != nil {
		return err
	}
	return s.editDraftCard(ctx, current, text, markup)
}

func (s *Service) retryFastCleanerStore(ctx context.Context, operation string, attempt func() error) error {
	return postgres.RetryTransient(ctx, attempt, func(err error, delay time.Duration) {
		s.logger.WarnContext(ctx, "fast_text_cleaner_storage_retrying", observability.LogAttrs(ctx,
			"operation", operation,
			"retry_delay", delay,
			"error", err,
		)...)
	})
}

func (s *Service) ProcessJob(ctx context.Context, job jobs.Envelope) error {
	switch job.JobType {
	case domain.JobTypeIngestText:
		return s.processIngestPayloadJob(ctx, job, s.handleText)
	case domain.JobTypeIngestAudio:
		return s.processIngestPayloadJob(ctx, job, s.handleAudio)
	case domain.JobTypeCleanDraft:
		var payload jobs.CleanDraftPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			return err
		}
		ctx = observability.WithUserID(ctx, payload.UserID)
		return s.handleCleanDraft(ctx, payload)
	default:
		return fmt.Errorf("unsupported ingest job type %s", job.JobType)
	}
}

func (s *Service) processIngestPayloadJob(ctx context.Context, job jobs.Envelope, handler func(context.Context, jobs.IngestPayload, time.Time) error) error {
	var payload jobs.IngestPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return err
	}
	ctx = observability.WithUserID(ctx, payload.UserID)
	localNow, err := s.currentLocalNow(ctx, payload.UserID)
	if err != nil {
		return err
	}
	s.logger.InfoContext(ctx, "ingest_job_started", observability.LogAttrs(ctx,
		"job_type", job.JobType,
		"message_kind", payload.Kind,
		"message_id", payload.MessageID,
		"local_now", localNow.Format(time.RFC3339),
	)...)
	return handler(ctx, payload, localNow)
}
