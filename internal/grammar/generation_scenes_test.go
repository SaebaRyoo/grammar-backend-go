package grammar

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestScenarioPlanContinuesAcrossEveryBatch(t *testing.T) {
	input := TrainingInput{Scene: "life", Scenes: []string{"work", "custom", "history", "work"}, CustomScene: "Living on an orbital research station", Count: 5}
	selected := []string{"work", "custom", "history"}
	counts := map[string]int{}
	for _, offset := range []int{0, 5, 10, 15, 20} {
		scenario, plan, err := scenarioPromptData(input, offset)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(scenario, "Work:") || !strings.Contains(scenario, input.CustomScene) || !strings.Contains(scenario, "History:") {
			t.Fatal("lost selected scenario description")
		}
		for index, item := range plan {
			want := selected[(offset+index)%len(selected)]
			if item.QuestionIndex != index || item.Scene != want {
				t.Fatalf("offset%d index%d got%+v want%s", offset, index, item, want)
			}
			if item.Scene == "custom" && item.Description != input.CustomScene {
				t.Fatal("custom description missing")
			}
			counts[item.Scene]++
		}
	}
	if counts["work"] != 9 || counts["custom"] != 8 || counts["history"] != 8 {
		t.Fatalf("unbalanced selection: %v", counts)
	}
	input.Scenes = []string{"work", "life"}
	text, _, err := scenarioPromptData(input, 0)
	if err != nil || strings.Contains(text, input.CustomScene) {
		t.Fatal("unselected custom data included")
	}
	if got := selectedScenarios(TrainingInput{Scene: "gaming"}); !reflect.DeepEqual(got, []string{"gaming"}) {
		t.Fatal("legacy single-scene input changed")
	}
	if _, _, err = scenarioPromptData(TrainingInput{Scenes: []string{"unknown"}, Count: 3}, 0); err == nil {
		t.Fatal("unknown topic accepted")
	}
}

func TestMixedScenarioPromptSurvivesIncrementalGeneration(t *testing.T) {
	input := generationFixtureInput()
	input.Count = 7
	input.Scenes = []string{"work", "custom", "history"}
	input.CustomScene = "Repairing a research station in orbit"
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		var data struct {
			Scenario string            `json:"scenario"`
			Plan     []plannedScenario `json:"scenarioPlan"`
			Previous []string          `json:"previousExamplesToAvoid"`
		}
		if err := json.Unmarshal([]byte(body.Messages[1].Content), &data); err != nil {
			t.Error(err)
			return
		}
		if !strings.Contains(data.Scenario, input.CustomScene) || !strings.Contains(data.Scenario, "Work:") {
			t.Error("lost mixed scenario input")
		}
		if !strings.Contains(body.Messages[0].Content, "Follow scenarioPlan exactly") {
			t.Error("scenario positions not required by prompt")
		}
		offset := len(data.Previous)
		for index, item := range data.Plan {
			if item.Scene != input.Scenes[(offset+index)%len(input.Scenes)] {
				t.Error("rotation reset at batch boundary")
			}
		}
		calls++
		writeAI(t, w, generationFixtureQuestions(offset, offset+len(data.Plan)))
	}))
	defer server.Close()
	g := &Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
	first, err := g.GenerateInitial(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	last, err := g.GenerateNext(context.Background(), input, first)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 5 || len(last) != 2 || calls != 2 {
		t.Fatalf("wrong batches: %d/%d calls%d", len(first), len(last), calls)
	}
}

func TestBankRotatesSelectedScenariosAndRejectsCustomFallback(t *testing.T) {
	bank := map[string]map[int][]BankTemplate{}
	for _, scene := range []string{"work", "life"} {
		bank[scene] = map[int][]BankTemplate{2: {}}
		for i := 0; i < 10; i++ {
			bank[scene][2] = append(bank[scene][2], BankTemplate{Sentence: fmt.Sprintf("%s setting %d ___ clearly.", scene, i), Correct: "works", Wrong: []string{"work", "working", "worked"}, Explanation: "A singular subject uses works."})
		}
	}
	g := &Generator{Content: generationFixtureContent(), Bank: bank}
	input := generationFixtureInput()
	input.Provider, input.Scene, input.Count = "bank", "history", 7
	input.Scenes = []string{"work", "life"}
	questions, err := g.GenerateInitial(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	for index, q := range questions {
		if !strings.HasPrefix(q.Sentence, input.Scenes[index%2]) {
			t.Fatalf("wrong scenario at%d: %s", index, q.Sentence)
		}
	}
	input.Scenes = []string{"work", "custom"}
	if _, err = g.GenerateInitial(context.Background(), input); err == nil {
		t.Fatal("custom scene silently fell back to built-in bank")
	}
}

func TestCardPlanUsesSelectedCategoriesAndExhaustsPoolBeforeRepeating(t *testing.T) {
	g := &Generator{Content: generationFixtureContent(), ScenarioCards: []ScenarioCard{
		{ID: "return", Category: "shopping", Scene: "life", Grammar: []string{"present simple"}},
		{ID: "receipt", Category: "shopping", Scene: "life", Grammar: []string{"modal verbs"}},
		{ID: "ladle", Category: "home", Scene: "life", Grammar: []string{"present simple"}},
		{ID: "shared", Category: "work", Scene: "work", Grammar: []string{"present simple"}},
		{ID: "bill", Category: "work", Scene: "work", Grammar: []string{"modal verbs"}},
	}}
	input := generationFixtureInput()
	input.Count, input.Scenes, input.ScenarioCategories = 12, []string{"life", "custom", "work"}, []string{"shopping"}
	input.CustomScene = "A choir rehearsing after its conductor has lost the score"
	if err := g.prepareScenarioCards(&input); err != nil {
		t.Fatal(err)
	}
	last := map[string]string{}
	for index, card := range input.scenarioCards {
		scene := input.Scenes[index%3]
		if scene == "custom" {
			if card != nil {
				t.Fatal("built-in card assigned to a custom scene")
			}
			continue
		}
		if card == nil || card.Scene != scene || (scene == "life" && card.Category != "shopping") || card.ID == last[scene] {
			t.Fatalf("unexpected card at question %d: %+v", index, card)
		}
		last[scene] = card.ID
	}
	// Restore the exact card snapshot from storage with a different live catalog.
	raw, err := json.Marshal(GenerationPlan{Input: input, ScenarioCards: input.scenarioCards})
	if err != nil {
		t.Fatal(err)
	}
	var saved GenerationPlan
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	g.ScenarioCards = nil
	saved.Input.scenarioCards = saved.ScenarioCards
	batches, err := planExerciseBatches(saved.Input)
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int{5, 10} {
		_, plan, err := scenarioPromptData(batches[offset/5], offset)
		if err != nil {
			t.Fatal(err)
		}
		for i, slot := range plan {
			if !reflect.DeepEqual(slot.Card, input.scenarioCards[offset+i]) || slot.RuleID != 2 {
				t.Fatalf("saved card or grammar assignment changed at question %d", offset+i)
			}
		}
	}
}

func TestSceneCardsRecognizeCurriculumGrammarNames(t *testing.T) {
	conditional := ScenarioCard{Grammar: []string{"first conditional"}}
	if grammarMatch(&conditional, lessonScenarioTerms(Rule{Title: "Conditional sentences"}, nil)) == 0 {
		t.Fatal("first conditional should match the conditional sentences lesson")
	}
	nounClauses := Rule{Title: "Noun clauses", Sections: []Section{
		{ID: "1010-1", Title: "Subject clauses and subject complements"},
		{ID: "1010-2", Title: "Embedded questions"},
	}}
	question := ScenarioCard{Grammar: []string{"indirect questions"}}
	if grammarMatch(&question, lessonScenarioTerms(nounClauses, []string{"1010-2"})) == 0 ||
		grammarMatch(&question, lessonScenarioTerms(nounClauses, []string{"1010-1"})) != 0 {
		t.Fatal("indirect questions should match the selected embedded questions section only")
	}
}
