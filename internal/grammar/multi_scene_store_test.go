package grammar

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSceneList(t *testing.T) {
	if got := SceneList("history", nil); !reflect.DeepEqual(got, []string{"history"}) {
		t.Fatal(got)
	}
	if got := SceneList("", nil); len(got) != 0 {
		t.Fatal(got)
	}
	selected := []string{"work", "custom"}
	got := SceneList("life", selected)
	got[0] = "history"
	if selected[0] != "work" {
		t.Fatal("mutated original scenario list")
	}
}

func TestMultiSceneStoreIntegration(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("requires isolated TEST_DATABASE_URL")
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(5)
	orm, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: db, ORM: orm, RetentionDays: 7}
	ctx := context.Background()
	root, _ := filepath.Abs("../..")
	if err = store.Migrate(ctx, root); err != nil {
		t.Fatal(err)
	}
	owner := "go-multi-scene-test:" + NewID()
	defer db.ExecContext(ctx, "DELETE FROM training_sessions WHERE owner_key=$1", owner)
	q := func() Exercise {
		return Exercise{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: "The team ___ its reports carefully.", Options: []string{"checks", "check", "checking", "checked"}, Answer: 0, Explanation: "A singular subject takes checks."}
	}
	selected := []string{"work", "life", "custom"}
	plan := &GenerationPlan{Input: TrainingInput{RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "work", Scenes: selected, CustomScene: "Cooking at sea", Provider: "deepseek", Count: 8}, Allocation: []RuleAllocation{{RuleID: 2, Count: 8}}}
	session := &Session{ID: NewID(), Owner: owner, RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "history", Scenes: selected, CustomScene: "Cooking at sea", Provider: "deepseek", QuestionCount: 8, Questions: []Exercise{q(), q(), q(), q(), q()}, GenerationPlan: plan}
	if err = store.SaveSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	if session.Scene != "work" {
		t.Fatal("legacy scene is not canonical first selection")
	}
	loaded, err := store.GetSession(ctx, session.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.Scenes, selected) || loaded.CustomScene != "Cooking at sea" || !reflect.DeepEqual(loaded.GenerationPlan.Input.Scenes, selected) {
		t.Fatalf("multi scenes lost: %+v", loaded)
	}
	public := PublicSession(loaded)
	if !reflect.DeepEqual(public["scenes"], selected) {
		t.Fatal("public scene list missing")
	}
	if err = store.AppendGenerated(ctx, session.ID, owner, 5, []Exercise{q(), q(), q()}); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.GetSession(ctx, session.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Questions) != 8 || !reflect.DeepEqual(loaded.GenerationPlan.Input.Scenes, selected) {
		t.Fatal("incremental append changed saved scenes")
	}
	summaries, err := store.ListSessions(ctx, owner)
	if err != nil || len(summaries) != 1 {
		t.Fatal(summaries, err)
	}
	if !reflect.DeepEqual(summaries[0].Scenes, selected) || summaries[0].Scene != "work" {
		t.Fatal("summary lost scenes", summaries)
	}
	// Rows inserted by an older client get the empty default but remain readable.
	if _, err = db.ExecContext(ctx, "UPDATE training_sessions SET scenes='{}',scene='history' WHERE id=$1", session.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.GetSession(ctx, session.ID, owner)
	if err != nil || !reflect.DeepEqual(loaded.Scenes, []string{"history"}) {
		t.Fatal("legacy fallback", loaded, err)
	}
	migration, err := os.ReadFile(filepath.Join(root, "db", "004-multi-scenes.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err = db.ExecContext(ctx, string(migration)); err != nil {
			t.Fatal("idempotent migration", err)
		}
	}
	var stored string
	if err = db.QueryRowContext(ctx, "SELECT scenes[1] FROM training_sessions WHERE id=$1", session.ID).Scan(&stored); err != nil || stored != "history" {
		t.Fatal("legacy backfill", stored, err)
	}
}
