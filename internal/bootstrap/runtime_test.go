package bootstrap

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadLeavesStartupUnreadyWhenPostgresIsUnavailable(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ready")
	t.Setenv("SHELFY_READY_FILE", marker)
	t.Setenv("SHELFY_BOT_TOKEN", "synthetic-fixture-token")
	t.Setenv("SHELFY_COPY_RUNTIME_PATH", "../../assets/copy/runtime.ru.yaml")
	t.Setenv("SHELFY_DATABASE_URL", "postgres://shelfy@/shelfy?host="+url.QueryEscape(dir)+"&port=5432&sslmode=disable")

	runtime, err := Load(t.Context(), false)
	defer runtime.Close()
	if err == nil || !strings.Contains(err.Error(), "ping database") {
		t.Fatalf("expected the PostgreSQL ping to fail, got %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readiness marker must be absent when PostgreSQL is unavailable, stat: %v", err)
	}
}
