package grammar

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLibraryUsesOnlyUnseenMatchesAndBillsRealCalls(t *testing.T) {
	store, _ := integrationStore(t)
	word := "marmalade"
	var calls, requested atomic.Int32
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := readDraft(t, r)
		calls.Add(1)
		qs := d.fixture()
		for i := range qs {
			n := requested.Add(1)
			if n > 7 {
				qs[i].Sentence = "Our market ___ a different fruit preserve with its bread."
				qs[i].Options[0] = "serves"
			}
			qs[i].Sentence += " (" + word + ")"
		}
		billingTestAI(t, w, qs)
	}))
	defer model.Close()
	catalog := vocabularyCatalog{"work": {"elementary": {{Book: "elementary", Scene: "work", Unit: 1, Words: []string{word}}}}}
	cfg := Config{DeepSeekKey: "test", DeepSeekBase: model.URL, DeepSeekModel: "library-test-" + NewID()}
	server := NewServer(cfg, store, &Generator{Content: generationFixtureContent(), Config: cfg, Vocabulary: catalog, Client: model.Client()})
	defer server.StopAIQueue()
	h := server.Handler()
	guest := func() string {
		g, _ := newOpaqueToken()
		cleanupBillingOwner(t, store, "guest:"+tokenHash(g))
		return g
	}
	run := func(g string, n int) *Session {
		t.Helper()
		input := trialInput(n)
		input.Scene, input.Scenes = "work", []string{"work"}
		var s Session
		apply := func(body []byte) {
			t.Helper()
			s = Session{}
			if err := json.Unmarshal(body, &s); err != nil {
				t.Fatal(err)
			}
			for _, q := range s.Questions {
				if q.Structure == nil || q.Explanation != "" || q.ID == "" {
					t.Fatal("invalid public question")
				}
			}
		}
		apply(billingTestCall(t, h, "training", input, "", g, 201))
		if len(s.Questions) != min(5, n) {
			t.Fatalf("first delivery %d of %d", len(s.Questions), n)
		}
		if n > 5 {
			for _, q := range s.Questions[:3] {
				billingTestCall(t, h, "training/"+s.ID+"/answer", map[string]any{"questionId": q.ID, "choice": 0}, "", g, 200)
			}
			apply(billingTestCall(t, h, "training/"+s.ID+"/refill", map[string]int{"generatedCount": 5}, "", g, 201))
		}
		if len(s.Questions) != n || s.GenerationStatus != "complete" || s.Billing == nil || s.Billing.Held != 0 {
			t.Fatalf("incomplete session %d of %d", len(s.Questions), n)
		}
		internal, err := store.GetSession(context.Background(), s.ID, "guest:"+tokenHash(g))
		if err != nil {
			t.Fatal(err)
		}
		return internal
	}
	checkUsage := func(s *Session, wantLibrary, wantCalls int) {
		t.Helper()
		var used, billed int
		if err := store.DB.QueryRow(`SELECT (SELECT count(*) FROM question_library_uses WHERE session_id=$1 AND source='reused'),
			(SELECT count(*) FROM billing_usage WHERE session_id=$1)`, s.ID).Scan(&used, &billed); err != nil {
			t.Fatal(err)
		}
		if used != wantLibrary || billed != wantCalls {
			t.Fatalf("got %d library questions, %d model usage rows, want %d/%d", used, billed, wantLibrary, wantCalls)
		}
	}
	first := run(guest(), 7)
	checkUsage(first, 0, 6)
	second := run(guest(), 7)
	checkUsage(second, 7, 0)
	if calls.Load() != 3 || requested.Load() != 7 {
		t.Fatal("cache hits regenerated paid questions")
	}
	original := map[string]string{}
	for _, q := range first.Questions {
		original[completedExample(q)] = q.ID
	}
	for _, q := range second.Questions {
		id := original[completedExample(q)]
		if id == "" || id == q.ID {
			t.Fatal("answer or fresh question ID lost on reuse")
		}
	}
	third := guest()
	a := run(third, 3)
	checkUsage(a, 3, 0)
	b := run(third, 5)
	checkUsage(b, 4, 2)
	if calls.Load() != 4 || requested.Load() != 8 {
		t.Fatal("a mixed batch should request only one new exercise")
	}
	for _, q := range a.Questions {
		if slices.ContainsFunc(b.Questions, func(other Exercise) bool { return completedExample(q) == completedExample(other) }) {
			t.Fatal("repeat for same learner")
		}
	}
}

func TestLibraryRechecksFrozenAssignmentsAndScope(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	owner := "user:" + NewID()
	q := libraryFixture("expense")
	q.origin = &questionOrigin{scene: "work", level: "A1"}
	defer store.DB.Exec("DELETE FROM question_library WHERE id=$1", libraryKey(q))
	defer store.DB.Exec("DELETE FROM training_sessions WHERE owner_key=$1", owner)
	s := &Session{ID: NewID(), Owner: owner, Provider: "deepseek", Scene: "work", RuleIDs: []int{2}, Questions: []Exercise{q}}
	if err := store.SaveSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	lib := libraryReader{store: store, owner: "guest:" + NewID()}
	catalog := vocabularyCatalog{"work": {"elementary": {{Book: "elementary", Scene: "work", Unit: 2, Words: []string{"expense", "report", "account", "budget"}}}}}
	check := func(initial bool, scene, level, provider, word string, want int) {
		t.Helper()
		jobs := []questionJob{{lesson: generationRule{RuleID: 2, Level: level, Sections: []generationSection{{SectionID: "2-1"}}}, scene: plannedScenario{Scene: scene, RuleID: 2, Vocabulary: []string{word}}}}
		plan := []VocabularyUnit{{Book: "elementary", Scene: scene, Words: []string{word}}}
		hits, err := lib.match(ctx, provider, catalog, jobs, []int{0}, plan, initial, newQuestionSet(nil))
		if err != nil || len(hits) != want {
			t.Fatalf("got %d matches, want %d: %v", len(hits), want, err)
		}
		if !initial && strings.Join(plan[0].Words, ",") != word {
			t.Fatal("changed frozen assignment")
		}
		if want == 1 && !usesVocabulary(completedExample(hits[0]), plan[0].Words) {
			t.Fatal("unrelated vocabulary")
		}
	}
	check(false, "work", "A1", "deepseek", "salary", 0)
	check(true, "work", "A1", "deepseek", "salary", 1)
	check(false, "work", "A1", "deepseek", "expense", 1)
	check(false, "home", "A1", "deepseek", "expense", 0)
	check(false, "work", "B1", "deepseek", "expense", 0)
	check(false, "work", "A1", "openai", "expense", 0)
	lib.owner = owner
	check(false, "work", "A1", "deepseek", "expense", 0)
}
