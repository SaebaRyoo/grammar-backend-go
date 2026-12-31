package grammar

import (
	"context"
	"testing"
	"time"
)

func libraryFixture(suffix string) Exercise {
	sentence := "Each day, our team ___ the " + suffix + " report."
	return Exercise{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: sentence,
		Options: []string{"checks", "check", "checking", "to check"}, Answer: 0,
		Explanation: "The singular subject takes checks. 主语是单数。", Structure: fixtureStructure(sentence)}
}

func TestLibraryHistorySurvivesSessionCleanup(t *testing.T) {
	store, root := integrationStore(t)
	ctx := context.Background()
	owner := "test-library:" + NewID()
	q := libraryFixture(NewID())
	other := libraryFixture(NewID())
	defer store.DB.Exec("DELETE FROM question_library WHERE id IN ($1,$2)", libraryKey(q), libraryKey(other))
	defer store.DB.Exec("DELETE FROM training_sessions WHERE owner_key=$1", owner)
	save := func(provider, scene string, qs ...Exercise) {
		t.Helper()
		s := &Session{ID: NewID(), Owner: owner, Provider: provider, Scene: scene, RuleIDs: []int{2}, Questions: qs, CreatedAt: time.Now().Add(-10 * 24 * time.Hour)}
		if err := store.SaveSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	copyQ := q
	copyQ.ID = NewID()
	copyQ.Options = []string{"to check", "checking", "check", "checks"}
	copyQ.Answer = 3
	save("deepseek", "work", q, copyQ)
	save("deepseek", "custom", other)
	other.ID = NewID()
	save("bank", "work", other)
	for range 2 {
		if err := store.Migrate(ctx, root); err != nil {
			t.Fatal(err)
		}
	}
	assertLibrary := func() {
		t.Helper()
		var entries, uses, ready int
		if err := store.DB.QueryRow(`SELECT count(distinct l.id),count(u.question_id),count(*) filter(where l.status='ready')
			FROM question_library l LEFT JOIN question_library_uses u ON u.library_id=l.id WHERE l.id IN ($1,$2)`, libraryKey(q), libraryKey(other)).Scan(&entries, &uses, &ready); err != nil {
			t.Fatal(err)
		}
		if entries != 1 || uses != 2 || ready != 0 {
			t.Fatalf("archived %d entries, %d deliveries, %d ready without review", entries, uses, ready)
		}
	}
	assertLibrary()
	copyQ.ID = NewID()
	save("deepseek", "work", copyQ)
	if count, err := store.SyncQuestionLibrary(ctx); err != nil || count != 1 {
		t.Fatalf("startup backfill: %d, %v", count, err)
	}
	copyQ.ID = NewID()
	save("deepseek", "work", copyQ)
	if _, err := store.Cleanup(ctx, 100, 2, false); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.DB.QueryRow("SELECT count(*) FROM question_library_uses WHERE library_id=$1", libraryKey(q)).Scan(&count); err != nil || count != 4 {
		t.Fatalf("lost legacy deliveries at cleanup: %d, %v", count, err)
	}
}

func TestHistoricalSceneCannotAssumeDisplayOrder(t *testing.T) {
	s := &Session{Scenes: []string{"work", "home"}, QuestionCount: 4, GenerationPlan: &GenerationPlan{
		Input: TrainingInput{Count: 4, RuleIDs: []int{2}}, Allocation: []RuleAllocation{{RuleID: 2, Count: 4}},
		Vocabulary: []VocabularyUnit{{Scene: "work", Words: []string{"meeting"}}, {Scene: "home", Words: []string{"window"}}},
	}}
	q := libraryFixture("monthly")
	if historicalScene(s, q) != "" {
		t.Fatal("ambiguous scene was guessed")
	}
	s.GenerationPlan.Vocabulary[0].Words = []string{"report"}
	if historicalScene(s, q) != "work" {
		t.Fatal("lost unique scene match")
	}
	s.GenerationPlan.Vocabulary[1].Words = []string{"checks"}
	if historicalScene(s, q) != "" {
		t.Fatal("multiple matching scenes should be held out")
	}
}

func TestPlainExerciseStaysPrivateDuringSyncAndCleanup(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	owner := "test-plain:" + NewID()
	q := libraryFixture(NewID())
	q.Structure = nil
	q.origin = &questionOrigin{scene: "work", level: "A1"}
	s := &Session{ID: NewID(), Owner: owner, Provider: "deepseek", Scene: "work", RuleIDs: []int{2},
		Questions: []Exercise{q}, CreatedAt: time.Now().Add(-10 * 24 * time.Hour)}
	defer store.DB.Exec("DELETE FROM question_library WHERE id=$1", libraryKey(q))
	defer store.DB.Exec("DELETE FROM training_sessions WHERE owner_key=$1", owner)
	if err := store.SaveSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	// Check the commit lock against another training of the same learner,
	// even though the original was never put into the shared library.
	repeat := libraryFixture("another")
	repeat.Sentence = q.Sentence
	repeat.Structure = fixtureStructure(q.Sentence)
	repeat.origin = q.origin
	other := &Session{ID: NewID(), Owner: owner, Provider: "deepseek", Scene: "work", RuleIDs: []int{2}, Questions: []Exercise{repeat}}
	if err := store.SaveSession(ctx, other); err == nil {
		t.Fatal("same example accepted during a concurrent training")
	}
	if _, err := store.SyncQuestionLibrary(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Cleanup(ctx, 100, 2, false); err != nil {
		t.Fatal(err)
	}
	var archived, purged bool
	if err := store.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM question_library WHERE id=$1),purged_at IS NOT NULL
		FROM training_sessions WHERE id=$2`, libraryKey(q), s.ID).Scan(&archived, &purged); err != nil || archived || !purged {
		t.Fatal("private exercise was archived or not expired", err)
	}
}
