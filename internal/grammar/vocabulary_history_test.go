package grammar

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestVocabularyPrefersUncoveredTermsWithinSceneAndLevel(t *testing.T) {
	catalog := vocabularyCatalog{
		"travel": {
			"elementary": {
				{Book: "elementary", Unit: 1, Scene: "travel", Words: []string{"train", "airport", "flight"}},
				{Book: "elementary", Unit: 2, Scene: "travel", Words: []string{"CHECK-IN", "hotel", "boarding pass", "luggage", "tram", "taxi", "ferry", "visa"}},
			},
			"intermediate": {{Book: "intermediate", Unit: 3, Scene: "travel", Words: []string{"wrong volume"}}},
		},
		"work": {"elementary": {{Book: "elementary", Unit: 4, Scene: "work", Words: []string{"wrong scene"}}}},
	}
	history := indexTargets(catalog)
	history.count(Exercise{Sentence: "We ___ at the hotel after a flight from the airport by train.", Options: []string{"check in", "boarding pass", "tram", "taxi"}, Explanation: "luggage"}, 1, 0, false)
	g := Generator{Content: generationFixtureContent(), Vocabulary: catalog}
	input := TrainingInput{RuleIDs: []int{2}, Count: 3, Provider: "deepseek", Scene: "travel"}
	if err := g.planVocabulary(&input, history); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i, u := range input.vocabulary {
		if len(u.Words) != 3 || u.Book != "elementary" || u.Scene != "travel" || i < 2 && u.Unit != 2 || i == 2 && u.Unit != 1 {
			t.Fatalf("lost scene, volume or rotation: %+v", input.vocabulary)
		}
		if i == 2 {
			break
		}
		for _, w := range u.Words {
			if seen[w] || history.words[strings.ToLower(w)].Questions != 0 {
				t.Fatalf("offered repeated term %s instead of unused choices", w)
			}
			seen[w] = true
		}
	}
	if !slices.Equal(catalog["travel"]["elementary"][1].Words, []string{"CHECK-IN", "hotel", "boarding pass", "luggage", "tram", "taxi", "ferry", "visa"}) {
		t.Fatal("catalog was modified")
	}
	s := Server{Generator: &g}
	saved := slices.Clone(input.vocabulary)
	if err := s.prepareTrainingVocabulary(context.Background(), &input); err != nil || !reflect.DeepEqual(saved, input.vocabulary) {
		t.Fatal("a saved plan was overwritten", err)
	}
	custom := TrainingInput{RuleIDs: []int{2}, Count: 3, Provider: "deepseek", Scene: "custom", CustomScene: "hotel"}
	if err := s.prepareTrainingVocabulary(context.Background(), &custom); err != nil || custom.vocabulary[0].Words[0] != "hotel" {
		t.Fatal("lost explicit custom topic", err)
	}
}

func TestVocabularyHistoryUsesOnlyCommittedLibraryExamples(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	owner := "coverage:" + NewID()
	unique := strings.ReplaceAll(NewID(), "-", "")
	q := libraryFixture("weekly")
	q.Sentence = "We reserved ___ yesterday."
	q.Options = []string{"distractor" + unique, "a train-" + unique, "extra" + unique, "other" + unique}
	q.Answer = 1
	q.Explanation = "Explanation" + unique
	q.Structure = fixtureStructure(q.Sentence)
	q.origin = &questionOrigin{scene: "work", level: "A1"}
	defer store.DB.Exec("DELETE FROM question_library WHERE id=$1", libraryKey(q))
	defer store.DB.Exec("DELETE FROM training_sessions WHERE owner_key=$1", owner)
	session := &Session{ID: NewID(), Owner: owner, Provider: "deepseek", Scene: "work", RuleIDs: []int{2}, Questions: []Exercise{q}}
	if err := store.SaveSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	word := "train " + unique
	catalog := vocabularyCatalog{"work": {"elementary": {{Book: "elementary", Unit: 1, Scene: "work", Words: []string{word, q.Options[0], q.Options[2], q.Explanation}}}}}
	server := Server{Store: store, Generator: &Generator{Content: generationFixtureContent(), Vocabulary: catalog}}
	newPlan := func() []string {
		t.Helper()
		input := TrainingInput{RuleIDs: []int{2}, Count: 3, Scene: "work", Provider: "deepseek"}
		if err := server.prepareTrainingVocabulary(ctx, &input); err != nil {
			t.Fatal(err)
		}
		return input.vocabulary[0].Words
	}
	if words := newPlan(); slices.Contains(words, word) || len(words) != 3 {
		t.Fatal("a covered word displaced a new word", words)
	}
	local := Exercise{Sentence: "We chose ___.", Options: []string{q.Options[0], q.Options[2]}}
	server.history.record([]Exercise{local})
	if !slices.Contains(newPlan(), q.Options[0]) {
		t.Fatal("a private question affected global coverage")
	}
	local.origin = &questionOrigin{scene: "work", level: "A1"}
	server.history.record([]Exercise{local})
	if !slices.Contains(newPlan(), q.Options[0]) {
		t.Fatal("a plain exercise affected shared coverage")
	}
	local.Structure = fixtureStructure(local.Sentence)
	server.history.record([]Exercise{local})
	words := newPlan()
	if !slices.Contains(words[:2], q.Options[2]) || !slices.Contains(words[:2], q.Explanation) {
		t.Fatal("local delivery missing from cached coverage", words)
	}
}
