package grammar

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestViperConfigPrecedence(t *testing.T) {
	for _, key := range []string{"POSTGRES_HOST", "POSTGRES_PORT", "POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DATABASE"} {
		t.Setenv(key, "")
	}
	t.Setenv("POSTGRES_PORT", "5432")
	path := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(path, []byte("POSTGRES_HOST=127.0.0.1\nPOSTGRES_PORT=6000\nPOSTGRES_USER=learner\nPOSTGRES_PASSWORD=file-pass\nPOSTGRES_DATABASE=grammar_dev\nAPP_URL=https://example.test\nQUESTION_RETENTION_DAYS=14\nCORS_ORIGINS=https://mobile.test,https://other.test\n"), 0600); err != nil {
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
	if c.DatabaseDSN != "postgresql://learner:file-pass@127.0.0.1:5432/grammar_dev" {
		t.Fatal("expected file settings with the port overridden by the environment")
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

func TestPostgresEnv(t *testing.T) {
	const password = "p@ss:/?#% +$&"
	t.Setenv("POSTGRES_HOST", "postgres")
	t.Setenv("POSTGRES_PORT", "5432")
	t.Setenv("POSTGRES_HOST_PORT", "5433")
	t.Setenv("POSTGRES_USER", "app@grammar")
	t.Setenv("POSTGRES_PASSWORD", password)
	t.Setenv("POSTGRES_DATABASE", "grammar dev")
	c, err := EnvConfig()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.ParseConfig(c.DatabaseDSN)
	if err != nil {
		t.Fatal("pgx could not parse the generated DSN")
	}
	if conn.Host != "postgres" || conn.Port != 5432 || conn.User != "app@grammar" || conn.Password != password || conn.Database != "grammar dev" {
		t.Fatal("PostgreSQL settings did not round trip through pgx")
	}
	for _, tc := range []struct{ key, value string }{
		{"POSTGRES_HOST", ""}, {"POSTGRES_USER", ""}, {"POSTGRES_DATABASE", ""}, {"POSTGRES_PASSWORD", ""},
		{"POSTGRES_PORT", "0"}, {"POSTGRES_PORT", "65536"}, {"POSTGRES_PORT", "invalid"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if _, err := EnvConfig(); err == nil || !strings.Contains(err.Error(), tc.key) || strings.Contains(err.Error(), password) {
				t.Fatalf("expected an error naming %s without credentials", tc.key)
			}
		})
	}
}
