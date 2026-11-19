package grammar

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestIncrementalStoreIntegration(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires isolated TEST_DATABASE_URL")
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(8)
	orm, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: db, ORM: orm, RetentionDays: 7}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Migrate(ctx, root); err != nil {
		t.Fatal(err)
	}
	owner := "go-incremental-test:" + NewID()
	defer db.ExecContext(context.Background(), `DELETE FROM training_sessions WHERE owner_key=$1`, owner)
	q := func() Exercise {
		return Exercise{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: "The team ___ its final reports every week.", Options: []string{"checks", "check", "checking", "checked"}, Answer: 0, Explanation: "A singular subject takes checks."}
	}
	first := []Exercise{q(), q(), q(), q(), q()}
	plan := &GenerationPlan{Input: TrainingInput{RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "work", Provider: "deepseek", Count: 8}, Allocation: []RuleAllocation{{RuleID: 2, Count: 8}}}
	session := &Session{ID: NewID(), Owner: owner, RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "work", Provider: "deepseek", Questions: first, Attempts: []Attempt{}, QuestionCount: 8, GenerationPlan: plan}
	if err = store.SaveSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	current, err := store.GetSession(ctx, session.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if current.QuestionCount != 8 || len(current.Questions) != 5 || current.GenerationStatus != "pending" || current.GenerationPlan == nil || current.GenerationPlan.Allocation[0].Count != 8 {
		t.Fatal("full plan or target count did not survive persistence", current)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		locked, e := store.WithGenerationLock(ctx, session.ID, owner, func(workCtx context.Context, s *Session) error {
			close(started)
			select {
			case <-release:
				return nil
			case <-workCtx.Done():
				return workCtx.Err()
			}
		})
		if !locked && e == nil {
			e = &APIError{Status: 500, Message: "generation lock was not acquired"}
		}
		result <- e
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("generation callback did not start")
	}
	secondCalled := false
	locked, err := store.WithGenerationLock(ctx, session.ID, owner, func(context.Context, *Session) error { secondCalled = true; return nil })
	if err != nil || locked || secondCalled {
		t.Fatal("duplicate generation callback ran", locked, secondCalled, err)
	}
	gradeCtx, gradeCancel := context.WithTimeout(ctx, time.Second)
	_, err = store.SubmitAnswer(gradeCtx, session.ID, owner, first[0].ID, 0)
	gradeCancel()
	if err != nil {
		t.Fatal("generation advisory lock blocked grading", err)
	}
	close(release)
	if err = <-result; err != nil {
		t.Fatal(err)
	}
	for _, question := range first[1:] {
		if _, err = store.SubmitAnswer(ctx, session.ID, owner, question.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	current, err = store.GetSession(ctx, session.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if current.CompletedAt != nil {
		t.Fatal("training completed at the end of its first batch")
	}
	if err = store.SetGenerationState(ctx, session.ID, owner, "failed", "Temporary provider failure"); err != nil {
		t.Fatal(err)
	}
	failed, err := store.GetSession(ctx, session.ID, owner)
	if err != nil || failed.GenerationStatus != "failed" || len(failed.Questions) != 5 || len(failed.Attempts) != 5 {
		t.Fatal("failed generation discarded existing progress", failed, err)
	}
	final := []Exercise{q(), q(), q()}
	if err = store.AppendGenerated(ctx, session.ID, owner, 5, final); err != nil {
		t.Fatal(err)
	}
	current, err = store.GetSession(ctx, session.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if current.GenerationStatus != "complete" || current.GenerationError != "" || len(current.Questions) != 8 || current.CompletedAt != nil || current.Questions[0].ID != first[0].ID {
		t.Fatal("appended batch did not preserve session progress", current)
	}
	if err = store.AppendGenerated(ctx, session.ID, owner, 5, final); errorStatus(err) != 409 {
		t.Fatal("stale batch append was accepted", err)
	}
	for _, question := range final {
		if _, err = store.SubmitAnswer(ctx, session.ID, owner, question.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	current, err = store.GetSession(ctx, session.ID, owner)
	if err != nil || current.CompletedAt == nil || len(current.Attempts) != 8 {
		t.Fatal("training did not complete at the requested target", current, err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE training_sessions SET expires_at=now()-interval '1 second' WHERE id=$1`, session.ID); err != nil {
		t.Fatal(err)
	}
	if err = store.AppendGenerated(ctx, session.ID, owner, 8, []Exercise{q()}); errorStatus(err) != 410 {
		t.Fatal("expired session allowed append", err)
	}
	locked, err = store.WithGenerationLock(ctx, session.ID, "another-owner", func(context.Context, *Session) error { t.Error("foreign generation callback ran"); return nil })
	if !locked || errorStatus(err) != 404 {
		t.Fatal("foreign generation accessed session", locked, err)
	}
}
