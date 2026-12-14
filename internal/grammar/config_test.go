package grammar

import (
	"os"
	"path/filepath"
	"testing"
)

func TestViperConfigPrecedence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(path, []byte("DATABASE_URL=postgres://example\nAPP_URL=https://example.test\nQUESTION_RETENTION_DAYS=14\nCORS_ORIGINS=https://mobile.test,https://other.test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUESTION_RETENTION_DAYS", "7")
	t.Setenv("API_ADDR", ":9090")
	t.Setenv("AI_CONCURRENCY", "12")
	t.Setenv("AI_QUEUE_CAPACITY", "500")
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.RetentionDays != 7 || c.ListenAddr != ":9090" || !c.SecureCookies || len(c.AllowedOrigins) != 3 {
		t.Fatalf("unexpected config: days=%d addr=%s secure=%t origins=%d", c.RetentionDays, c.ListenAddr, c.SecureCookies, len(c.AllowedOrigins))
	}
	if c.AIConcurrency != 12 || c.AIQueueCapacity != 500 {
		t.Fatal("AI limits were not loaded")
	}
	t.Setenv("AI_CONCURRENCY", "0")
	if _, err = LoadConfig(path); err == nil {
		t.Fatal("zero concurrency can stall the queue")
	}
	t.Setenv("AI_CONCURRENCY", "12")
	t.Setenv("COOKIE_SECURE", "invalid")
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("invalid boolean accepted")
	}
}
