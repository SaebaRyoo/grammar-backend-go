package grammar

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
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
		if !strings.Contains(scenario, "work:") || !strings.Contains(scenario, "history:") {
			t.Fatal("lost selected scenario description")
		}
		for index, item := range plan {
			want := selected[(offset+index)%len(selected)]
			if item.QuestionIndex != index || item.Scene != want {
				t.Fatalf("offset%d index%d got%+v want%s", offset, index, item, want)
			}
			if item.Scene == "custom" && strings.Count(scenario, input.CustomScene) != 1 {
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
	var calls atomic.Int32
	server := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := readDraft(t, r)
		custom := false
		for _, item := range d.ScenarioPlan {
			i := item.QuestionIndex
			want := input.Scenes[i%len(input.Scenes)]
			if item.Scene != want || !strings.Contains(d.Scenario, want+":") {
				t.Errorf("lost assignment at position %d: %+v", i, d)
			}
			custom = custom || want == "custom"
		}
		if strings.Contains(d.Scenario, input.CustomScene) != custom || strings.Count(d.Scenario, input.CustomScene) > 1 {
			t.Error("incorrect custom scene context")
		}
		calls.Add(1)
		writeAI(t, w, d.fixture())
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
	if len(first) != 5 || len(last) != 2 || calls.Load() != 3 {
		t.Fatalf("wrong batches: %d/%d calls%d", len(first), len(last), calls.Load())
	}
}

func TestModelRepairsOnlyTheQuestionThatMissedItsVocabulary(t *testing.T) {
	input := generationFixtureInput()
	input.Scene = "leisure"
	for _, word := range []string{"guild", "door", "healer"} {
		input.vocabulary = append(input.vocabulary, VocabularyUnit{Scene: input.Scene, Words: []string{word}})
	}
	var calls atomic.Int32
	server := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		d := readDraft(t, r)
		i := d.ScenarioPlan[0].QuestionIndex
		if len(d.RejectedQuestions) == 0 {
			writeAI(t, w, d.fixture())
			return
		}
		if i != 1 || !reflect.DeepEqual(d.ScenarioPlan[0].Vocabulary, []string{"door"}) ||
			len(d.RejectedQuestions) != 1 || !strings.Contains(d.RejectedQuestions[0].Feedback, "vocabulary") {
			t.Errorf("unexpected repair request: %+v", d)
		}
		replacement := generationFixtureQuestions(1, 2)
		replacement[0].QuestionIndex = answerIndex(1)
		replacement[0].Sentence = strings.Replace(replacement[0].Sentence, "gate", "door", 1)
		writeAI(t, w, replacement)
	}))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
	questions, err := g.Generate(context.Background(), input)
	if err != nil || len(questions) != 3 || calls.Load() != 2 {
		t.Fatalf("repair failed: %v, calls=%d", err, calls.Load())
	}
	for i, q := range questions {
		if !usesVocabulary(completedExample(q), input.vocabulary[i].Words) {
			t.Errorf("question %d missed its word", i)
		}
	}
}
