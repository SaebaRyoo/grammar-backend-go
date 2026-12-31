package grammar

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"

	"github.com/rs/zerolog/log"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Migrate uses the same migration ledger and SQL files as the existing Node app,
// so an existing PostgreSQL database can be reused without resetting user data.
func (s *Store) Migrate(ctx context.Context, dataRoot string) error {
	days := s.RetentionDays
	if days == 0 {
		days = 7
	}
	if days < 1 || days > 3650 {
		return fmt.Errorf("QUESTION_RETENTION_DAYS must be between 1 and 3650")
	}
	entries, err := os.ReadDir(filepath.Join(dataRoot, "db"))
	if err != nil {
		return err
	}
	names := []string{}
	pattern := regexp.MustCompile(`^\d+.*\.sql$`)
	for _, entry := range entries {
		if !entry.IsDir() && pattern.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	raw, err := os.ReadFile(filepath.Join(dataRoot, "data", "content.json"))
	if err != nil {
		return err
	}
	tx, err := s.beginORM(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('grammar_schema_migrations'))`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS grammar_schema_migrations(name text PRIMARY KEY,applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `SELECT set_config('app.question_retention_days',$1,true)`, strconv.Itoa(days)); err != nil {
		return err
	}
	appliedCount := 0
	for _, name := range names {
		var applied bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM grammar_schema_migrations WHERE name=$1)`, name).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		sql, readErr := os.ReadFile(filepath.Join(dataRoot, "db", name))
		if readErr != nil {
			return readErr
		}
		if _, err = tx.ExecContext(ctx, string(sql)); err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if err = tx.db.Table("grammar_schema_migrations").Create(map[string]any{"name": name}).Error; err != nil {
			return err
		}
		appliedCount++
	}
	contentChanged, err := syncSeed(ctx, tx, "content.json", raw, func() error {
		return seedContent(tx, raw)
	})
	if err != nil {
		return err
	}
	scenesChanged, err := syncSeed(ctx, tx, "scenes.json", sceneData, func() error {
		return seedScenes(tx)
	})
	if err != nil {
		return err
	}
	archived, err := archiveHistoricalQuestions(ctx, tx, nil)
	if err != nil {
		return fmt.Errorf("archive historical exercises: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	log.Info().Int("archived", archived).Int("sql_applied", appliedCount).Bool("content_synced", contentChanged).
		Bool("scenes_synced", scenesChanged).Msg("database migration complete")
	return nil
}

// The migration advisory lock serializes this check with other deployments.
// Keep the marker and the corresponding data in the same transaction.
func syncSeed(ctx context.Context, tx ormConnection, source string, raw []byte, apply func() error) (bool, error) {
	checksum := fmt.Sprintf("%x", sha256.Sum256(raw))
	var current bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
        SELECT 1 FROM grammar_seed_state WHERE source=$1 AND checksum=$2
    )`, source, checksum).Scan(&current); err != nil || current {
		return false, err
	}
	if err := apply(); err != nil {
		return false, fmt.Errorf("sync %s: %w", source, err)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO grammar_seed_state (source, checksum) VALUES ($1, $2)
        ON CONFLICT (source) DO UPDATE SET checksum=EXCLUDED.checksum, synced_at=now()`, source, checksum)
	return err == nil, err
}

func seedContent(tx ormConnection, raw []byte) error {
	var content struct {
		Rules     []json.RawMessage `json:"rules"`
		Materials []json.RawMessage `json:"materials"`
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		return err
	}
	for _, rawRule := range content.Rules {
		var rule struct {
			ID                 int `json:"id"`
			Slug, Title, Level string
			Sections           []struct{ ID, Title, HTML string }
		}
		if err := json.Unmarshal(rawRule, &rule); err != nil {
			return err
		}
		ruleRow := map[string]any{"id": rule.ID, "slug": rule.Slug, "title": rule.Title, "level": rule.Level, "content": gorm.Expr("?::jsonb", string(rawRule))}
		if err := tx.db.Table("grammar_rules").Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"slug", "title", "level", "content"})}).Create(ruleRow).Error; err != nil {
			return err
		}
		for position, section := range rule.Sections {
			sectionRow := map[string]any{"id": section.ID, "rule_id": rule.ID, "title": section.Title, "content_html": section.HTML, "position": position}
			if err := tx.db.Table("grammar_sections").Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"title", "content_html", "position"})}).Create(sectionRow).Error; err != nil {
				return err
			}
		}
	}
	for _, rawMaterial := range content.Materials {
		var material struct{ Slug, Title, Level string }
		if err := json.Unmarshal(rawMaterial, &material); err != nil {
			return err
		}
		materialRow := map[string]any{"slug": material.Slug, "title": material.Title, "level": material.Level, "content": gorm.Expr("?::jsonb", string(rawMaterial))}
		if err := tx.db.Table("learning_materials").Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "slug"}}, DoUpdates: clause.AssignmentColumns([]string{"title", "level", "content"})}).Create(materialRow).Error; err != nil {
			return err
		}
	}
	return nil
}

func seedScenes(tx ormConnection) error {
	for _, scene := range vocabularyScenes {
		if err := tx.db.Table("training_scenes").Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"label", "description"})}).Create(map[string]any{"id": scene.ID, "label": scene.Label, "description": scene.Zh}).Error; err != nil {
			return err
		}
	}
	return nil
}
