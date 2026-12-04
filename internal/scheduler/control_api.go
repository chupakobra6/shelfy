package scheduler

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/igor/shelfy/internal/domain"
	"github.com/igor/shelfy/internal/observability"
	"github.com/igor/shelfy/internal/storage/postgres"
	"github.com/igor/shelfy/internal/telegram"
	"github.com/igor/shelfy/internal/worker"
)

const (
	controlRunDueSettleTimeout      = 5 * time.Second
	controlRunDueSettlePollInterval = 100 * time.Millisecond
	controlActionPrefix             = "/control/e2e/actions"
	controlBindingHeader            = "X-Shelfy-Control-Binding"
)

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	if !s.enableE2EControl {
		return mux
	}
	binding := rand.Text()
	mux.HandleFunc("/control/e2e/identity", func(w http.ResponseWriter, r *http.Request) {
		s.handleE2EIdentity(w, r, binding)
	})
	actions := http.NewServeMux()
	actions.HandleFunc("/time/set", s.handleSetTime)
	actions.HandleFunc("/time/advance", s.handleAdvanceTime)
	actions.HandleFunc("/time/clear", s.handleClearTime)
	actions.HandleFunc("/jobs/run-due", s.handleRunDue)
	actions.HandleFunc("/digests/reconcile", s.handleReconcile)
	actions.HandleFunc("/reset", s.handleE2EReset)
	mux.Handle(controlActionPrefix+"/", requireControlBinding(binding, http.StripPrefix(controlActionPrefix, actions)))
	return mux
}

func requireControlBinding(binding string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(binding), []byte(r.Header.Get(controlBindingHeader))) != 1 {
			http.Error(w, "Shelfy control instance was not verified for this request", http.StatusPreconditionFailed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type e2eControlIdentity struct {
	UserID  int64  `json:"user_id"`
	BotID   int64  `json:"bot_id"`
	Binding string `json:"binding"`
}

func (s *Service) handleE2EIdentity(w http.ResponseWriter, r *http.Request, binding string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	bot, err := s.tg.GetMe(r.Context())
	if err != nil {
		http.Error(w, "could not verify Shelfy bot identity", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(e2eControlIdentity{UserID: s.e2eTestUserID, BotID: bot.ID, Binding: binding})
}

func (s *Service) handleSetTime(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Now string `json:"now"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	value, err := time.Parse(time.RFC3339, strings.TrimSpace(body.Now))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.store.SetClockOverride(r.Context(), &value); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "now": value.UTC().Format(time.RFC3339)})
}

func (s *Service) handleAdvanceTime(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Duration string `json:"duration"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	delta, err := time.ParseDuration(body.Duration)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	value, err := s.store.AdvanceClock(r.Context(), delta)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "now": value.UTC().Format(time.RFC3339)})
}

func (s *Service) handleClearTime(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.store.SetClockOverride(r.Context(), nil); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Service) handleRunDue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Limit              int   `json:"limit"`
		IncludeMaintenance *bool `json:"include_maintenance"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	includeMaintenance := true
	if body.IncludeMaintenance != nil {
		includeMaintenance = *body.IncludeMaintenance
	}
	if includeMaintenance {
		if err := s.RunMaintenanceTick(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	store, ok := s.store.(*postgres.Store)
	if !ok {
		http.Error(w, "scheduler control requires postgres store", http.StatusInternalServerError)
		return
	}
	processed, limitReached, err := worker.DrainDue(r.Context(), s.logger, store, "scheduler-control", s, body.Limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.waitForSettledJobTypes(r.Context(), controlRelevantJobTypes(s.AllowedTypes())); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":                  true,
		"processed_jobs":      processed,
		"include_maintenance": includeMaintenance,
		"limit_reached":       limitReached,
	})
}

func (s *Service) handleReconcile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err := s.cleanupDigestMessages(r.Context()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func (s *Service) handleE2EReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	result, err := s.store.ResetE2EUserState(r.Context(), s.e2eTestUserID, s.defaultTimezone, s.digestLocalTime)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.bestEffortResetCleanup(r.Context(), result)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":                            true,
		"user_id":                       result.UserID,
		"chat_id":                       result.ChatID,
		"settings_found":                result.SettingsFound,
		"cleared_dashboard_message_id":  result.ClearedDashboardMessageID,
		"cleanup_attempted_message_ids": result.CleanupAttemptedMessageIDs,
		"deleted": map[string]any{
			"drafts":   result.Deleted.Drafts,
			"products": result.Deleted.Products,
			"digests":  result.Deleted.Digests,
			"jobs":     result.Deleted.Jobs,
		},
	})
}

func (s *Service) bestEffortResetCleanup(ctx context.Context, result postgres.E2EResetResult) {
	if !result.SettingsFound || result.ChatID == 0 {
		return
	}
	for _, messageID := range result.CleanupAttemptedMessageIDs {
		if err := s.tg.DeleteMessage(ctx, result.ChatID, messageID); err != nil {
			if telegram.IsMissingMessageTargetError(err) {
				continue
			}
			s.logger.WarnContext(ctx, "e2e_reset_cleanup_delete_failed", observability.LogAttrs(ctx,
				"user_id", result.UserID,
				"chat_id", result.ChatID,
				"message_id", messageID,
				"error", err,
			)...)
		}
	}
}

func controlRelevantJobTypes(jobTypes []string) []string {
	filtered := make([]string, 0, len(jobTypes))
	for _, jobType := range jobTypes {
		if jobType == domain.JobTypeDeleteMessages {
			continue
		}
		filtered = append(filtered, jobType)
	}
	return filtered
}

func (s *Service) waitForSettledJobTypes(ctx context.Context, jobTypes []string) error {
	if len(jobTypes) == 0 {
		return nil
	}
	deadline := time.Now().Add(controlRunDueSettleTimeout)
	for {
		now, err := s.store.CurrentNow(ctx, time.Now().UTC())
		if err != nil {
			return err
		}
		activeCount, err := s.store.CountActiveJobsUpTo(ctx, jobTypes, now)
		if err != nil {
			return err
		}
		if activeCount == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for job types to settle: %v", jobTypes)
		}
		timer := time.NewTimer(controlRunDueSettlePollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
