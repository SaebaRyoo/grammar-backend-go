package grammar

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestPublicVocabularyScenes(t *testing.T) {
	cfg := Config{DataRoot: "../.."}
	g, err := LoadGenerator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := NewServer(cfg, nil, g).Handler()
	for _, prefix := range []string{"/api", "/api/v1"} {
		response := routerCall(h, "GET", prefix+"/scenes", "", "")
		var data struct{ Scenes []vocabularyScene }
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &data) != nil || len(data.Scenes) != 13 || !reflect.DeepEqual(data.Scenes, vocabularyScenes) {
			t.Fatalf("%s scene catalog: %s", prefix, response.Body.String())
		}
		if strings.Contains(response.Body.String(), "words") || strings.Contains(response.Body.String(), "categories") {
			t.Fatal("unexpected extra data")
		}
		ids := map[string]bool{}
		for _, s := range data.Scenes {
			if ids[s.ID] || s.Zh == "" || s.Label == "" || s.Icon == "" || len(g.Vocabulary[s.ID]) != 4 {
				t.Fatalf("incomplete or duplicated scene %v", s)
			}
			ids[s.ID] = true
		}
		for _, id := range []string{"life", "gaming", "history", "shared"} {
			if ids[id] {
				t.Fatalf("legacy or private scene %q", id)
			}
		}
	}
}

func TestVocabularySelectionFollowsRuleAndSurvivesResume(t *testing.T) {
	catalog, err := loadVocabulary("../..")
	if err != nil {
		t.Fatal(err)
	}
	g := Generator{Vocabulary: catalog, Content: &Content{Rules: []Rule{{ID: 1, Level: "A1"}, {ID: 2, Level: "B1"}, {ID: 3, Level: "B2"}, {ID: 4, Level: "C1"}}}}
	books := map[int]string{1: "elementary", 2: "intermediate", 3: "upper", 4: "advanced"}
	input := TrainingInput{RuleIDs: []int{1, 2, 3, 4}, Count: 16, Scenes: []string{"food", "travel", "school"}, Provider: "deepseek"}
	if err := g.prepareVocabulary(&input); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(GenerationPlan{Input: input, Vocabulary: input.vocabulary})
	var saved GenerationPlan
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if len(saved.Input.vocabulary) != 0 || len(saved.Vocabulary) != input.Count {
		t.Fatal("server-owned plan must be separate from client input")
	}
	saved.Input.vocabulary = saved.Vocabulary
	if err := g.prepareVocabulary(&saved.Input); err != nil {
		t.Fatal(err)
	}
	batches, err := planExerciseBatches(saved.Input)
	if err != nil {
		t.Fatal(err)
	}
	offset := 0
	for _, batch := range batches {
		_, plan, err := scenarioPromptData(batch, offset)
		if err != nil {
			t.Fatal(err)
		}
		for i, item := range plan {
			u := input.vocabulary[offset+i]
			if u.Scene != input.Scenes[(offset+i)%len(input.Scenes)] || item.Scene != u.Scene || item.RuleID != batch.ruleOrder[i] || u.Book != books[item.RuleID] || !slices.Equal(item.Vocabulary, u.Words) || len(u.Words) == 0 || len(u.Words) > 3 {
				t.Fatalf("incorrect selection %d: %+v %+v", offset+i, item, u)
			}
		}
		offset += batch.Count
	}
}

func TestVocabularySamplingAndCustomTopics(t *testing.T) {
	catalog, err := loadVocabulary("../..")
	if err != nil {
		t.Fatal(err)
	}
	s := newVocabularySampler(catalog)
	seen := map[int]bool{}
	for range catalog["travel"]["elementary"] {
		unit, err := s.pick("travel", "A2", "", 3)
		if err != nil || seen[unit.Unit] {
			t.Fatalf("unit repeated early: %+v, %v", unit, err)
		}
		seen[unit.Unit] = true
	}
	for topic, word := range map[string]string{"预订酒店房间": "hotel", "Did you bring the file?": "bring"} {
		unit, err := s.pick("custom", "A2", topic, 3)
		if err != nil || !slices.Contains(unit.Words, word) {
			t.Fatalf("missing explicit word for %s: %+v %v", topic, unit, err)
		}
	}
	for topic, want := range map[string]string{
		"在机场办理登机手续":            "travel",
		"和朋友去旅行":               "travel",
		"travel with a friend": "travel",
		"a job interview":      "work",
		"XYZ 987":              "shared",
	} {
		unit, err := s.pick("custom", "B1", topic, 3)
		if err != nil || unit.Scene != want || len(unit.Words) == 0 {
			t.Fatalf("%s: %+v %v", topic, unit, err)
		}
	}
}

func TestOnlyVocabularyInCorrectCompletedSentenceCounts(t *testing.T) {
	questions := []Exercise{
		{Sentence: "She is ___ now.", Options: []string{"training", "train"}, Explanation: "Take the train."},
		{Sentence: "We ___ at noon.", Options: []string{"CHECK IN"}},
		{Sentence: "Choose the right sentence.", Options: []string{"The bus is late.", "I took the train."}},
		{Sentence: "This custom topic takes precedence."},
	}
	plan := []plannedScenario{{Vocabulary: []string{"train"}}, {Vocabulary: []string{"check-in"}}, {Vocabulary: []string{"train"}}, {Scene: "custom", Vocabulary: []string{"train"}}}
	for i, q := range questions {
		job := questionJob{scene: plan[i], lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}}
		raw := generationFixtureQuestions(0, 1)[0]
		raw.Sentence = q.Sentence
		if i == 0 {
			raw.Explanation = q.Explanation
		}
		if i == 3 {
			raw.Sentence = "This ___ topic takes precedence."
		}
		copy(raw.Options, q.Options)
		_, err := job.validate(raw, nil)
		if (err != nil) != (i == 0 || i == 2) {
			t.Errorf("vocabulary check for %d: %v", i, err)
		}
	}
}

func TestGrammarVocabularyUsesCatalogFormsOnlyInCorrectSentence(t *testing.T) {
	g, err := LoadGenerator(Config{DataRoot: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	job := questionJob{lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}},
		scene: plannedScenario{Scene: "travel", Vocabulary: []string{"check in"}}}
	q := generationFixtureQuestions(0, 1)[0]
	q.Sentence = "We ___ at the hotel yesterday."
	q.Options[0], q.Options[1] = "checked in", "arrived"
	q.Explanation = "We checked in yesterday."
	if _, err := job.validate(q, g.glossary); err != nil {
		t.Fatal("catalogued verb form should be allowed", err)
	}
	q.Answer = answerIndex(1)
	if _, err := job.validate(q, g.glossary); err == nil {
		t.Fatal("inflection found only in a distractor and explanation counted")
	}
	if g.glossary.usesAssignedWord("We are retraining.", []string{"train"}) ||
		g.glossary.usesAssignedWord("We check in.", []string{"checked in"}) {
		t.Fatal("substring or reverse alias counted as an assigned form")
	}
}

func TestBankUsesSelectedVocabularyInRotation(t *testing.T) {
	g, err := LoadGenerator(Config{DataRoot: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	input := TrainingInput{RuleIDs: []int{2}, Scenes: []string{"travel", "food"}, Provider: "bank", Count: 7}
	qs, err := g.generateBank(input)
	if err != nil || len(qs) != 7 {
		t.Fatalf("bank generation: %v", err)
	}
	for i, q := range qs {
		var words []string
		for _, unit := range g.Vocabulary[input.Scenes[i%2]]["elementary"] {
			words = append(words, unit.Words...)
		}
		if !usesVocabulary(completedExample(q), words) {
			t.Fatalf("incorrect scene for %d: %s", i, completedExample(q))
		}
	}
	input.Scenes = []string{"custom"}
	if _, err := g.generateBank(input); err == nil {
		t.Fatal("custom bank scene accepted")
	}
}
