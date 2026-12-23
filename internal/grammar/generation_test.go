package grammar

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func generationFixtureContent() *Content {
	return &Content{Rules: []Rule{{ID: 2, Title: "Present Simple", Level: "A1", Sections: []Section{{ID: "2-1", Title: "Uses", Text: "Use the present simple for routines."}}}}}
}
func generationFixtureInput() TrainingInput {
	return TrainingInput{RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "gaming", Provider: "deepseek", Count: 3}
}
func answerIndex(n int) *int { return &n }
func generationExamples() []string {
	return []string{
		"Guild leaders share resources before every raid.",
		"Why does this gate open only at midnight?",
		"Our healer never leaves a teammate behind because every member of our guild deserves a chance to finish the quest.",
		"Do you recognize the symbol on that shield?",
		"There is a hidden passage beneath the tower that connects the castle to a quiet village near the river.",
		"Water freezes quickly in the northern mountains.",
		"I do not own enough coins to buy armor because the merchant raised the price after yesterday's battle.",
	}
}
func generationFixtureQuestions(start, end int) []wireQuestion {
	qs := []wireQuestion{}
	for _, text := range generationExamples()[start:end] {
		first, rest, _ := strings.Cut(text, " ")
		qs = append(qs, wireQuestion{RuleID: 2, SectionID: "2-1", Sentence: "___ " + rest, Options: []string{first, "incorrect one", "incorrect two", "incorrect three"}, Answer: answerIndex(0), Explanation: "The main clause follows the selected grammar rule. 主句符合所选语法规则。"})
	}
	return qs
}
func fixtureStructure(sentence string) *SentenceStructure {
	first, rest, _ := strings.Cut(sentence, " ")
	return &SentenceStructure{Sentence: []SentencePart{
		{Text: first + " ", Role: "subject"}, {Text: rest, Role: "predicate"},
	}}
}

func writeAI(t *testing.T, w http.ResponseWriter, questions []wireQuestion) {
	t.Helper()
	for index := range questions {
		if questions[index].Structure == nil {
			questions[index].Structure = fixtureStructure(questions[index].Sentence)
		}
	}
	b, err := json.Marshal(map[string]any{"questions": questions})
	if err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(b)}}}})
}

func TestDraftContractAllowsShortStemsButRejectsMalformedQuestions(t *testing.T) {
	job := questionJob{lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}}
	makeDraft := func() wireQuestion {
		return wireQuestion{RuleID: 2, SectionID: "2-1", Sentence: "I ___ OK.", Answer: answerIndex(0),
			Options: []string{"am", "is", "are", "be"}, Explanation: "Use am with I. I 与 am 搭配。"}
	}
	if _, err := job.validate(makeDraft(), nil); err != nil {
		t.Fatal("a short sentence should reach review", err)
	}
	for _, change := range []func(*wireQuestion){
		func(q *wireQuestion) { q.Sentence = " " },
		func(q *wireQuestion) { q.Sentence = "I ____." },
		func(q *wireQuestion) { q.Sentence = "I __." },
		func(q *wireQuestion) { q.Sentence = "I ___ and ___." },
		func(q *wireQuestion) { q.Options = q.Options[:3] },
		func(q *wireQuestion) { q.Options[1] = " AM " },
		func(q *wireQuestion) { q.Options[1] = "___" },
		func(q *wireQuestion) { q.Options[1] = "" },
		func(q *wireQuestion) { q.Answer = nil },
		func(q *wireQuestion) { q.Answer = answerIndex(-1) },
		func(q *wireQuestion) { q.Answer = answerIndex(4) },
		func(q *wireQuestion) { q.Explanation = "     " },
	} {
		q := makeDraft()
		change(&q)
		if _, err := job.validate(q, nil); err == nil {
			t.Errorf("malformed draft accepted: %+v", q)
		}
	}
}

func TestParallelReviewKeepsPendingExamplesOutOfAcceptedSet(t *testing.T) {
	set := newQuestionSet(nil)
	first := Exercise{Sentence: "Alex ___ home.", Options: []string{"walks"}}
	second := Exercise{Sentence: "Sam ___ home.", Options: []string{"walks"}}
	if _, ok := set.beginReview(&first); !ok {
		t.Fatal("first draft unexpectedly blocked")
	}
	examples, ok := set.beginReview(&second)
	if !ok || len(examples) != 1 || examples[0] != "Alex walks home." || len(set.examplesToAvoid()) != 0 {
		t.Fatal("pending examples should be visible only for comparison", examples)
	}
	if set.finishReview(&first, false) || !set.finishReview(&second, true) || len(set.pending) != 0 {
		t.Fatal("failed review retained")
	}
	for _, duplicate := range []Exercise{
		{Sentence: " SAM   ___ home. ", Options: []string{"runs"}},
		{Sentence: "___ walks home.", Options: []string{"Sam"}},
	} {
		if _, ok := set.beginReview(&duplicate); ok {
			t.Fatal("duplicate stem or completed example reached review")
		}
	}
}
func TestAIProvidersAcceptShortB1BatchOnFirstAttempt(t *testing.T) {
	for _, provider := range []string{"deepseek", "openai"} {
		t.Run(provider, func(t *testing.T) {
			var calls atomic.Int32
			server := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/chat/completions" {
					t.Errorf("path %s", r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer test-key" {
					t.Error("authorization missing")
				}
				var body struct {
					Messages []struct {
						Content string `json:"content"`
					}
					MaxTokens int `json:"max_tokens"`
				}
				json.NewDecoder(r.Body).Decode(&body)
				if body.MaxTokens != 2700 {
					t.Errorf("tokens %d", body.MaxTokens)
				}
				if !strings.Contains(body.Messages[0].Content, "30%") {
					t.Error("prompt missing complexity policy")
				}
				var user struct {
					LongSentencePlan json.RawMessage  `json:"longSentencePlan"`
					Allocation       []RuleAllocation `json:"questionAllocation"`
				}
				json.Unmarshal([]byte(body.Messages[1].Content), &user)
				if user.LongSentencePlan != nil {
					t.Error("request imposed a long-sentence plan")
				}
				if len(user.Allocation) != 1 || user.Allocation[0].Count != 1 {
					t.Error("wrong quota")
				}
				index := parseDraft(t, body.Messages[1].Content).index()
				writeAI(t, w, generationFixtureQuestions(index, index+1))
			}))
			defer server.Close()
			content := generationFixtureContent()
			content.Rules[0].Level = "B1"
			g := Generator{Content: content, Config: Config{DeepSeekKey: "test-key", DeepSeekBase: server.URL, OpenAIKey: "test-key", OpenAIBase: server.URL}, Client: server.Client()}
			input := generationFixtureInput()
			input.Provider = provider
			input.Count = 5
			questions, err := g.GenerateInitial(context.Background(), input)
			if err != nil {
				t.Fatal(err)
			}
			if len(questions) != 5 || calls.Load() != 5 {
				t.Fatalf("questions %d calls %d", len(questions), calls.Load())
			}
			for _, q := range questions {
				if q.ID == "" || q.SectionID != "2-1" {
					t.Fatal("missing exercise identity/focus")
				}
			}
		})
	}
}
func TestAIOnlyRetriesTheMalformedQuestion(t *testing.T) {
	var calls [7]atomic.Int32
	server := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := readDraft(t, r)
		i := d.index()
		attempt := calls[i].Add(1)
		if i >= 5 && len(d.PreviousExamplesToAvoid) < 5 {
			t.Error("lost earlier examples")
		}
		if i == 6 && attempt == 1 {
			writeAI(t, w, nil)
			return
		}
		if attempt > 1 && d.ValidationReminder == "" {
			t.Error("missing schema feedback")
		}
		writeAI(t, w, generationFixtureQuestions(i, i+1))
	}))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "key", DeepSeekBase: server.URL}, Client: server.Client()}
	input := generationFixtureInput()
	input.Count = 7
	questions, err := g.Generate(context.Background(), input)
	if err != nil || len(questions) != 7 {
		t.Fatalf("questions %d: %v", len(questions), err)
	}
	for i := range calls {
		want := int32(1)
		if i == 6 {
			want++
		}
		if calls[i].Load() != want {
			t.Errorf("position %d generated %d times", i, calls[i].Load())
		}
	}
}
func TestAIRejectsInvalidOutputWithoutBankFallback(t *testing.T) {
	var calls atomic.Int32
	server := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); writeAI(t, w, []wireQuestion{}) }))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "key", DeepSeekBase: server.URL}, Client: server.Client()}
	if _, err := g.Generate(context.Background(), generationFixtureInput()); err == nil {
		t.Fatal("invalid model output accepted")
	}
	if calls.Load() != 3*maxQuestionAttempts {
		t.Fatalf("calls %d", calls.Load())
	}
	g.Config.DeepSeekKey = ""
	if _, err := g.Generate(context.Background(), generationFixtureInput()); err == nil {
		t.Fatal("missing key accepted")
	}
	if calls.Load() != 3*maxQuestionAttempts {
		t.Fatal("request made without key")
	}
}
func TestBankCatalogEveryRuleAndScenario(t *testing.T) {
	g, err := LoadGenerator(Config{DataRoot: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	content := *g.Content
	for _, topic := range vocabularyScenes {
		scene := topic.ID
		for _, rule := range content.Rules {
			if rule.AITrainingOnly {
				input := TrainingInput{RuleIDs: []int{rule.ID}, Scene: scene, Provider: "bank", Count: 3}
				if err := normalizeInput(&input, &content); err == nil {
					t.Fatalf("expected explicit bank restriction for notebook rule %d", rule.ID)
				}
				input.Provider = "deepseek"
				if err := normalizeInput(&input, &content); err != nil {
					t.Fatalf("notebook AI training rejected for rule %d: %v", rule.ID, err)
				}
				continue
			}
			questions, err := g.Generate(context.Background(), TrainingInput{RuleIDs: []int{rule.ID}, Scene: scene, Provider: "bank", Count: 50})
			if err != nil {
				t.Fatalf("%s rule%d: %v", scene, rule.ID, err)
			}
			if len(questions) != 50 {
				t.Fatalf("count%d", len(questions))
			}
			var words []string
			for _, unit := range g.Vocabulary[scene][vocabularyBook(rule.Level)] {
				words = append(words, unit.Words...)
			}
			seen := map[string]bool{}
			for _, q := range questions {
				if !usesVocabulary(completedExample(q), words) {
					t.Fatalf("bank word outside %s / %s for rule %d: %s", scene, rule.Level, rule.ID, completedExample(q))
				}
				key := fmt.Sprint(q.Sentence, q.Options[q.Answer])
				if seen[key] {
					t.Fatalf("duplicate bank %s rule%d", scene, rule.ID)
				}
				seen[key] = true
				if len(q.Options) != 4 || q.SectionID == "" {
					t.Fatal("invalid bank exercise")
				}
				if err := validateSentenceStructure(q); err != nil {
					t.Fatalf("invalid structure for bank %s rule%d: %v", scene, rule.ID, err)
				}
			}
		}
	}
}
