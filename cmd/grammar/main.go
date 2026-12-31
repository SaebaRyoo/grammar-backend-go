package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	"grammar/backend/internal/grammar"
	_ "time/tzdata"
)

func main() {
	if err := newRoot().Execute(); err != nil {
		log.Error().Err(err).Msg("command failed")
		os.Exit(1)
	}
}
func newRoot() *cobra.Command {
	var configPath string
	root := &cobra.Command{Use: "grammar", Short: "Grammar API, migrations and retention worker", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().StringVar(&configPath, "config", "", "optional YAML/JSON/dotenv configuration file (environment overrides file)")
	withStore := func(fn func(context.Context, grammar.Config, *grammar.Store) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			c, err := grammar.LoadConfig(configPath)
			if err != nil {
				return err
			}
			level, err := zerolog.ParseLevel(c.LogLevel)
			if err != nil {
				return err
			}
			zerolog.SetGlobalLevel(level)
			log.Logger = zerolog.New(os.Stdout).With().Timestamp().Logger()
			// GORM owns the PostgreSQL connection pool. Complex retention/locking SQL stays explicit.
			orm, err := gorm.Open(postgres.Open(c.DatabaseDSN), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent), DisableAutomaticPing: true})
			if err != nil {
				return err
			}
			db, err := orm.DB()
			if err != nil {
				return err
			}
			defer db.Close()
			configurePool(db)
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			check, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = db.PingContext(check)
			cancel()
			if err != nil {
				return fmt.Errorf("PostgreSQL connection failed: %w", err)
			}
			return fn(ctx, c, &grammar.Store{DB: db, ORM: orm, RetentionDays: c.RetentionDays})
		}
	}
	serve := &cobra.Command{Use: "serve", Short: "Run the Gin HTTP API", Args: cobra.NoArgs, RunE: withStore(func(ctx context.Context, c grammar.Config, store *grammar.Store) error {
		g, err := grammar.LoadGenerator(c)
		if err != nil {
			return err
		}
		archived, err := store.SyncQuestionLibrary(ctx)
		if err != nil {
			return fmt.Errorf("sync question library (run migrate before serving): %w", err)
		}
		log.Info().Int("archived", archived).Msg("question library synchronized")
		api := grammar.NewServer(c, store, g)
		api.StartAIQueue()
		defer api.StopAIQueue()
		server := &http.Server{Addr: c.ListenAddr, Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
		go func() {
			<-ctx.Done()
			shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdown)
		}()
		log.Info().Str("address", c.ListenAddr).Msg("Gin API listening")
		err = server.ListenAndServe()
		if err == http.ErrServerClosed {
			return nil
		}
		return err
	})}
	migrate := &cobra.Command{Use: "migrate", Short: "Apply versioned SQL migrations and content seeds", Args: cobra.NoArgs, RunE: withStore(func(ctx context.Context, c grammar.Config, s *grammar.Store) error {
		return s.Migrate(ctx, c.DataRoot)
	})}
	var reportHTML bool
	stats := &cobra.Command{Use: "library-stats", Short: "Report archived AI exercises and EVU word coverage", Args: cobra.NoArgs, RunE: withStore(func(ctx context.Context, c grammar.Config, s *grammar.Store) error {
		return s.LibraryStats(ctx, c.DataRoot, reportHTML, os.Stdout)
	})}
	stats.Flags().BoolVar(&reportHTML, "html", false, "Write a self-contained, searchable report to stdout")
	var execute, dry bool
	cleanup := &cobra.Command{Use: "cleanup", Short: "Preview or delete expired question content, preserving scores", Args: cobra.NoArgs, RunE: withStore(func(ctx context.Context, c grammar.Config, s *grammar.Store) error {
		if execute && dry {
			return fmt.Errorf("choose --run or --dry-run")
		}
		result, err := s.Cleanup(ctx, 100, 100, !execute)
		if err == nil {
			log.Info().Interface("result", result).Msg("retention cleanup")
		}
		return err
	})}
	cleanup.Flags().BoolVar(&execute, "run", false, "delete expired question content")
	cleanup.Flags().BoolVar(&dry, "dry-run", false, "preview only (default)")
	worker := &cobra.Command{Use: "worker", Short: "Clean up on startup and every 24h; retry failures in 5m", Args: cobra.NoArgs, RunE: withStore(func(ctx context.Context, c grammar.Config, s *grammar.Store) error {
		for {
			job, cancel := context.WithTimeout(ctx, 2*time.Minute)
			result, err := s.Cleanup(job, 100, 100, false)
			cancel()
			delay := 24 * time.Hour
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				log.Error().Err(err).Msg("retention cleanup failed")
				delay = 5 * time.Minute
			} else {
				log.Info().Interface("result", result).Msg("retention cleanup")
			}
			log.Info().Time("nextRun", time.Now().Add(delay)).Msg("cleanup scheduled")
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
	})}
	health := &cobra.Command{Use: "healthcheck", Short: "Check local API readiness", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		url := os.Getenv("API_HEALTH_URL")
		if url == "" {
			url = "http://127.0.0.1:8080/healthz"
		}
		client := &http.Client{Timeout: 3 * time.Second}
		response, err := client.Get(url)
		if err != nil {
			return fmt.Errorf("API healthcheck failed")
		}
		defer response.Body.Close()
		_, _ = io.Copy(io.Discard, response.Body)
		if response.StatusCode != 200 {
			return fmt.Errorf("API is not ready: %d", response.StatusCode)
		}
		return nil
	}}
	access := &cobra.Command{Use: "admin-access <grant|revoke> <email>", Short: "Grant or revoke dashboard access for an existing account", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if args[0] != "grant" && args[0] != "revoke" {
			return fmt.Errorf("choose grant or revoke")
		}
		return withStore(func(ctx context.Context, _ grammar.Config, s *grammar.Store) error {
			return s.SetAdminAccess(ctx, args[1], args[0] == "grant")
		})(cmd, args)
	}}
	credits := &cobra.Command{Use: "credits-access <grant|revoke> <email>", Short: "Grant or revoke unlimited credits for an existing account", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		if args[0] != "grant" && args[0] != "revoke" {
			return fmt.Errorf("choose grant or revoke")
		}
		return withStore(func(ctx context.Context, _ grammar.Config, s *grammar.Store) error {
			return s.SetUnlimitedCredits(ctx, args[1], args[0] == "grant")
		})(cmd, args)
	}}
	root.AddCommand(serve, migrate, stats, cleanup, worker, health, access, credits)
	return root
}
func configurePool(db *sql.DB) {
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
}
