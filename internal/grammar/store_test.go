package grammar

import (
	"context"
	"database/sql"
	"errors"
	_ "github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func integrationStore(t *testing.T) (*Store, string) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires isolated TEST_DATABASE_URL")
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(5)
	orm, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: db, ORM: orm, RetentionDays: 7}
	ctx := context.Background()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Migrate(ctx, root); err != nil {
		t.Fatal(err)
	}
	return store, root
}

func TestStoreIntegration(t *testing.T) {
	store, root := integrationStore(t)
	db, ctx := store.DB, context.Background()
	if err := store.Migrate(ctx, root); err != nil {
		t.Fatal("repeat migration:", err)
	}
	owner := "go-store-test:" + NewID()
	defer db.ExecContext(ctx, `DELETE FROM training_sessions WHERE owner_key=$1`, owner)
	q := func() Exercise {
		return Exercise{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: "The team ___ its reports carefully.", Options: []string{"checks", "check", "checking", "checked"}, Answer: 0, Explanation: "The singular subject takes checks."}
	}
	session := &Session{ID: NewID(), Owner: owner, RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "work", Provider: "bank", Questions: []Exercise{q(), q(), q()}, Attempts: []Attempt{}}
	if err := store.SaveSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	if session.QuestionCount != 3 || session.ExpiresAt.Sub(session.CreatedAt) != 7*24*time.Hour {
		t.Fatal("retention metadata missing")
	}
	loaded, err := store.GetSession(ctx, session.ID, owner)
	if err != nil || loaded == nil {
		t.Fatal("could not load saved session", err)
	}
	// pgx writes timestamptz values at microsecond precision.
	if want := session.ExpiresAt.Truncate(time.Microsecond); !loaded.ExpiresAt.Equal(want) {
		t.Fatalf("stored expiry = %v, want %v", loaded.ExpiresAt, want)
	}
	if len(loaded.Questions) != 3 || loaded.Questions[0].Options[0] != "checks" {
		t.Fatal("questions round trip failed")
	}
	if foreign, e := store.GetSession(ctx, session.ID, "other-owner"); e != nil || foreign != nil {
		t.Fatal("foreign owner access allowed", e)
	}
	if _, err = store.SubmitAnswer(ctx, session.ID, owner, session.Questions[1].ID, 0); errorStatus(err) != 409 {
		t.Fatal("out of order answer accepted:", err)
	}
	type submission struct {
		attempt Attempt
		err     error
	}
	results := make(chan submission, 2)
	for range 2 {
		go func() {
			a, e := store.SubmitAnswer(ctx, session.ID, owner, session.Questions[0].ID, 0)
			results <- submission{a, e}
		}()
	}
	one, two := <-results, <-results
	if one.err != nil || two.err != nil || !one.attempt.Correct || !one.attempt.AnsweredAt.Equal(two.attempt.AnsweredAt) {
		t.Fatal("concurrent retries were not idempotent", one, two)
	}
	first := one.attempt
	again, err := store.SubmitAnswer(ctx, session.ID, owner, session.Questions[0].ID, 1)
	if err != nil || again.Choice != 0 || !again.AnsweredAt.Equal(first.AnsweredAt) {
		t.Fatal("retry counted twice", again, err)
	}
	if _, err = store.SubmitAnswer(ctx, session.ID, owner, session.Questions[1].ID, 1); err != nil {
		t.Fatal(err)
	}
	// Reapplying migrations must not change existing expiry or erase answer facts.
	store.RetentionDays = 14
	if err = store.Migrate(ctx, root); err != nil {
		t.Fatal(err)
	}
	reread, err := store.GetSession(ctx, session.ID, owner)
	if err != nil || reread == nil {
		t.Fatal("could not reload session after migration", err)
	}
	if !reread.ExpiresAt.Equal(loaded.ExpiresAt) {
		t.Fatalf("migration changed expiry from %v to %v", loaded.ExpiresAt, reread.ExpiresAt)
	}
	if len(reread.Attempts) != 2 {
		t.Fatalf("attempts after migration = %d, want 2", len(reread.Attempts))
	}
	before, err := store.Accuracy(ctx, owner, "Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 || before[0].History.Total != 2 || before[0].History.Correct != 1 {
		t.Fatal(before)
	}
	if _, err = store.Accuracy(ctx, owner, "Not/A_Timezone"); errorStatus(err) != 400 {
		t.Fatal("invalid timezone accepted")
	}
	if _, err = db.ExecContext(ctx, `UPDATE training_sessions SET expires_at=now()-interval '1 second' WHERE id=$1`, session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = store.GetSession(ctx, session.ID, owner); errorStatus(err) != 410 {
		t.Fatal("expired GET allowed", err)
	}
	if _, err = store.SubmitAnswer(ctx, session.ID, owner, session.Questions[0].ID, 0); errorStatus(err) != 410 {
		t.Fatal("expired submission allowed", err)
	}
	preview, err := store.Cleanup(ctx, 100, 100, true)
	if err != nil || preview.Sessions < 1 {
		t.Fatal("dry-run failure", preview, err)
	}
	lock, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = lock.ExecContext(ctx, `SELECT id FROM training_sessions WHERE id=$1 FOR UPDATE`, session.ID); err != nil {
		lock.Rollback()
		t.Fatal(err)
	}
	if _, err = store.Cleanup(ctx, 100, 100, false); err != nil {
		lock.Rollback()
		t.Fatal(err)
	}
	var count int
	if err = lock.QueryRowContext(ctx, `SELECT COUNT(*) FROM training_questions WHERE session_id=$1`, session.ID).Scan(&count); err != nil {
		lock.Rollback()
		t.Fatal(err)
	}
	if count != 3 {
		lock.Rollback()
		t.Fatal("cleanup did not skip locked session")
	}
	lock.Rollback()
	cleaned, err := store.Cleanup(ctx, 100, 100, false)
	if err != nil || cleaned.Sessions < 1 {
		t.Fatal("cleanup failed", cleaned, err)
	}
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM training_questions WHERE session_id=$1`, session.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("question content not removed", count, err)
	}
	after, err := store.Accuracy(ctx, owner, "Asia/Shanghai")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("scores changed after purge", before, after, err)
	}
	streak, err := store.studyStreak(ctx, owner, time.UTC, first.AnsweredAt)
	if err != nil || streak.CurrentDays != 1 || !streak.CheckedInToday {
		t.Fatal("check-in lost after purge", streak, err)
	}
	summaries, err := store.ListSessions(ctx, owner)
	if err != nil || len(summaries) != 1 {
		t.Fatal(summaries, err)
	}
	summary := summaries[0]
	if summary.QuestionCount != 3 || summary.AnsweredCount != 2 || summary.CorrectCount != 1 || !summary.Expired {
		t.Fatal("summary lost scores", summary)
	}
	if _, err = store.Cleanup(ctx, 100, 100, false); err != nil {
		t.Fatal("repeat cleanup failed", err)
	}
	foreignStats, err := store.Accuracy(ctx, "other-owner", "UTC")
	if err != nil || len(foreignStats) != 0 {
		t.Fatal("accuracy owner isolation failed", foreignStats, err)
	}
}
func errorStatus(err error) int {
	var api *APIError
	if errors.As(err, &api) {
		return api.Status
	}
	return 0
}

func TestGORMPositionalBinding(t *testing.T) {
	ddl := "CREATE FUNCTION example(text) RETURNS text AS $$ SELECT $1 $$ LANGUAGE sql"
	if untouched, args := gormSQL(ddl, nil); untouched != ddl || len(args) != 0 {
		t.Fatal("migration SQL was rebound", untouched, args)
	}
	query, args := gormSQL("UPDATE records SET a=$2 WHERE id=$1 OR parent_id=$1", []any{"identifier", 42})
	if query != "UPDATE records SET a=? WHERE id=? OR parent_id=?" || !reflect.DeepEqual(args, []any{42, "identifier", "identifier"}) {
		t.Fatal(query, args)
	}
}
