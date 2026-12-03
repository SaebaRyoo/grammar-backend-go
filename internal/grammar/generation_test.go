package grammar

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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
func writeAI(t *testing.T, w http.ResponseWriter, questions []wireQuestion) {
	t.Helper()
	for index := range questions {
		if questions[index].Structure == nil {
			questions[index].Structure = &SentenceStructure{Sentence: []SentencePart{{Text: questions[index].Sentence, Role: "other", Kind: "main_clause"}}}
		}
	}
	b, err := json.Marshal(map[string]any{"questions": questions})
	if err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(b)}}}})
}
func TestAIProvidersAcceptShortB1BatchOnFirstAttempt(t *testing.T) {
	for _, provider := range []string{"deepseek", "openai"} {
		t.Run(provider, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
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
				if body.MaxTokens != 8700 {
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
				if len(user.Allocation) != 1 || user.Allocation[0].Count != 5 {
					t.Error("wrong quota")
				}
				writeAI(t, w, generationFixtureQuestions(0, 5))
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
			if len(questions) != 5 || calls != 1 {
				t.Fatalf("questions %d calls %d", len(questions), calls)
			}
			for _, q := range questions {
				if q.ID == "" || q.SectionID != "2-1" {
					t.Fatal("missing exercise identity/focus")
				}
			}
		})
	}
}
func TestAIOnlyRetriesFailedBatch(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			}
		}
		json.NewDecoder(r.Body).Decode(&body)
		var user struct {
			Previous []string `json:"previousExamplesToAvoid"`
		}
		json.Unmarshal([]byte(body.Messages[1].Content), &user)
		expected := 0
		if calls > 1 {
			expected = 5
		}
		if len(user.Previous) != expected {
			t.Errorf("previous=%d expected%d", len(user.Previous), expected)
		}
		if calls == 2 {
			writeAI(t, w, []wireQuestion{})
			return
		}
		start, end := 0, 5
		if calls > 1 {
			start, end = 5, 7
		}
		writeAI(t, w, generationFixtureQuestions(start, end))
	}))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "key", DeepSeekBase: server.URL}, Client: server.Client()}
	input := generationFixtureInput()
	input.Count = 7
	questions, err := g.Generate(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if len(questions) != 7 || calls != 3 {
		t.Fatalf("questions%d calls%d", len(questions), calls)
	}
}
func TestAIRejectsInvalidOutputWithoutBankFallback(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; writeAI(t, w, []wireQuestion{}) }))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "key", DeepSeekBase: server.URL}, Client: server.Client()}
	if _, err := g.Generate(context.Background(), generationFixtureInput()); err == nil {
		t.Fatal("invalid model output accepted")
	}
	if calls != 2 {
		t.Fatalf("calls %d", calls)
	}
	g.Config.DeepSeekKey = ""
	if _, err := g.Generate(context.Background(), generationFixtureInput()); err == nil {
		t.Fatal("missing key accepted")
	}
	if calls != 2 {
		t.Fatal("request made without key")
	}
}
func TestBankCatalogEveryRuleAndScenario(t *testing.T) {
	data, err := os.ReadFile("../../data/content.json")
	if err != nil {
		t.Fatal(err)
	}
	var content Content
	if err = json.Unmarshal(data, &content); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile("../../data/question-bank.json")
	if err != nil {
		t.Fatal(err)
	}
	g := Generator{Content: &content}
	if err = json.Unmarshal(data, &g.Bank); err != nil {
		t.Fatal(err)
	}
	for _, scene := range []string{"work", "life", "gaming", "history"} {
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
			seen := map[string]bool{}
			for _, q := range questions {
				key := fmt.Sprint(q.Sentence, q.Options[q.Answer])
				if seen[key] {
					t.Fatalf("duplicate bank %s rule%d", scene, rule.ID)
				}
				seen[key] = true
				if len(q.Options) != 4 || q.SectionID == "" {
					t.Fatal("invalid bank exercise")
				}
			}
		}
	}
}
