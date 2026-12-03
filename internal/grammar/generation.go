package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

type Generator struct {
	Content       *Content
	ScenarioCards []ScenarioCard
	Config        Config
	Client        *http.Client
	Bank          map[string]map[int][]BankTemplate
}

func generationFailure(status int, message string) error {
	return &APIError{Status: status, Message: message}
}
func (g *Generator) Generate(ctx context.Context, input TrainingInput) ([]Exercise, error) {
	if g.Content == nil {
		return nil, generationFailure(503, "Lesson content is not available.")
	}
	if input.Provider == "bank" {
		return g.generateBank(input)
	}
	if err := g.prepareScenarioCards(&input); err != nil {
		return nil, err
	}
	batches, err := planExerciseBatches(input)
	if err != nil {
		return nil, generationFailure(400, err.Error())
	}
	questions := []Exercise{}
	for i, batch := range batches {
		generated, err := g.generateBatch(ctx, batch, questions)
		if err != nil {
			log.Error().Int("batch", i+1).Int("total", len(batches)).Int("completed", len(questions)).Msg("AI generation batch failed")
			return nil, err
		}
		questions = append(questions, generated...)
	}
	return questions, nil
}

// GenerateInitial makes only the first AI batch available. The complete input
// (including its frozen allocation) remains the plan for all later batches.
// The local bank is instant, so it can still return the complete set at once.
func (g *Generator) GenerateInitial(ctx context.Context, input TrainingInput) ([]Exercise, error) {
	if g.Content == nil {
		return nil, generationFailure(503, "Lesson content is not available.")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input.Provider == "bank" {
		return g.generateBank(input)
	}
	if err := g.prepareScenarioCards(&input); err != nil {
		return nil, err
	}
	return g.GenerateNext(ctx, input, nil)
}

// GenerateNext continues the original session-wide plan at a completed batch
// boundary, preserving the original rule allocation and accepted questions.
func (g *Generator) GenerateNext(ctx context.Context, input TrainingInput, previous []Exercise) ([]Exercise, error) {
	if g.Content == nil {
		return nil, generationFailure(503, "Lesson content is not available.")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	batches, err := planExerciseBatches(input)
	if err != nil {
		return nil, generationFailure(400, err.Error())
	}
	if len(previous) > input.Count {
		return nil, generationFailure(409, "The saved question count exceeds the session plan.")
	}
	expected := map[int]int{}
	offset := 0
	next := -1
	for i, batch := range batches {
		if offset == len(previous) {
			next = i
			break
		}
		if offset+batch.Count > len(previous) {
			return nil, generationFailure(409, "The saved questions do not end at a complete batch boundary.")
		}
		for _, item := range batch.Allocation {
			expected[item.RuleID] += item.Count
		}
		offset += batch.Count
	}
	actual := map[int]int{}
	for _, question := range previous {
		actual[question.RuleID]++
	}
	if len(actual) != len(expected) {
		return nil, generationFailure(409, "The saved questions no longer match the original grammar plan.")
	}
	for id, count := range expected {
		if actual[id] != count {
			return nil, generationFailure(409, "The saved questions no longer match the original grammar plan.")
		}
	}
	if len(previous) == input.Count {
		return []Exercise{}, nil
	}
	if next < 0 {
		return nil, generationFailure(409, "The next question batch could not be located.")
	}
	if input.Provider == "bank" {
		return nil, generationFailure(409, "Question-bank sessions are generated completely at the start.")
	}
	return g.generateBatch(ctx, batches[next], previous)
}

type generationSection struct {
	SectionID string `json:"sectionId"`
	Title     string `json:"title"`
	Content   string `json:"content"`
}
type generationRule struct {
	RuleID   int                 `json:"ruleId"`
	Title    string              `json:"title"`
	Level    string              `json:"level"`
	Sections []generationSection `json:"sections"`
}
type wireQuestion struct {
	RuleID      int                `json:"ruleId"`
	SectionID   string             `json:"sectionId"`
	Sentence    string             `json:"sentence"`
	Options     []string           `json:"options"`
	Answer      *int               `json:"answer"`
	Explanation string             `json:"explanation"`
	Structure   *SentenceStructure `json:"structure"`
}

var scenarioDescriptions = map[string]string{
	"work":    "Work: negotiations, deadlines, meetings, feedback, customer requests and troubleshooting.",
	"life":    "Everyday life: shopping, transport, cooking, plans, relationships and misunderstandings.",
	"gaming":  "Gaming: quests, strategy, resource management, cooperation, discoveries and consequences.",
	"history": "History: decisions, discoveries, social changes and events, without assuming specialist factual knowledge.",
}

func selectedSections(input TrainingInput, rule Rule) []generationSection {
	selected := map[string]bool{}
	for _, id := range input.SectionIDs {
		selected[id] = true
	}
	result := []generationSection{}
	for _, section := range rule.Sections {
		if len(selected) == 0 || selected[section.ID] {
			text := []rune(section.Text)
			if len(text) > 2200 {
				text = text[:2200]
			}
			result = append(result, generationSection{SectionID: section.ID, Title: section.Title, Content: string(text)})
		}
	}
	return result
}
func (g *Generator) generateBatch(ctx context.Context, input TrainingInput, previous []Exercise) ([]Exercise, error) {
	key, base, model := g.Config.DeepSeekKey, g.Config.DeepSeekBase, g.Config.DeepSeekModel
	if input.Provider == "openai" {
		key, base, model = g.Config.OpenAIKey, g.Config.OpenAIBase, g.Config.OpenAIModel
	}
	if input.Provider != "deepseek" && input.Provider != "openai" {
		return nil, generationFailure(400, "Choose a supported AI provider.")
	}
	if key == "" {
		return nil, generationFailure(503, "The selected AI provider is not configured. Add its API key or choose the question bank.")
	}
	if base == "" {
		if input.Provider == "deepseek" {
			base = "https://api.deepseek.com"
		} else {
			base = "https://api.openai.com/v1"
		}
	}
	if model == "" {
		if input.Provider == "deepseek" {
			model = "deepseek-flash"
		} else {
			model = "gpt-4.1-mini"
		}
	}
	lessons := []generationRule{}
	rulesByID := map[int]generationRule{}
	for _, id := range input.RuleIDs {
		found := false
		for _, r := range g.Content.Rules {
			if r.ID == id {
				lesson := generationRule{RuleID: r.ID, Title: r.Title, Level: r.Level, Sections: selectedSections(input, r)}
				if len(lesson.Sections) == 0 {
					return nil, generationFailure(400, "Choose at least one section for every rule.")
				}
				lessons = append(lessons, lesson)
				rulesByID[id] = lesson
				found = true
				break
			}
		}
		if !found {
			return nil, generationFailure(400, "Unknown grammar rule.")
		}
	}
	examples := []string{}
	for _, q := range previous {
		examples = append(examples, completedExample(q))
	}
	scenario, scenarioPlan, err := scenarioPromptData(input, len(previous))
	if err != nil {
		return nil, err
	}
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 95 * time.Second}
	}
	lastError := "The model did not return a valid exercise set."
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data := map[string]any{"scenario": scenario, "scenarioPlan": scenarioPlan, "lessons": lessons, "questionAllocation": input.Allocation, "previousExamplesToAvoid": examples}
		if attempt > 0 {
			data["validationReminder"] = lastError
		}
		userJSON, _ := json.Marshal(data)
		body := map[string]any{"model": model, "messages": []map[string]string{{"role": "system", "content": generationPrompt(input.Count)}, {"role": "user", "content": string(userJSON)}}, "response_format": map[string]string{"type": "json_object"}, "max_tokens": min(16000, 1200+input.Count*1500)}
		if input.Provider == "deepseek" {
			body["thinking"] = map[string]string{"type": "disabled"}
		}
		payload, _ := json.Marshal(body)
		accountingCtx := modelAttemptContext(ctx, input.Provider, model)
		requestCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, strings.TrimRight(base, "/")+"/chat/completions", bytes.NewReader(payload))
		if err != nil {
			cancel()
			return nil, generationFailure(503, "The AI provider URL is invalid.")
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		response, err := client.Do(req)
		if err != nil {
			cancel()
			recordModelAttempt(accountingCtx, input.Provider, model, attempt+1, 0, "network_error", "", nil)
			lastError = "The AI request failed or timed out."
			log.Warn().Str("provider", input.Provider).Int("attempt", attempt+1).Msg("AI batch request failed")
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(response.Body, 2*1024*1024+1))
		response.Body.Close()
		cancel()
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			recordModelAttempt(accountingCtx, input.Provider, model, attempt+1, response.StatusCode, "http_error", "", nil)
			log.Warn().Int("status", response.StatusCode).Str("provider", input.Provider).Msg("AI provider rejected request")
			return nil, generationFailure(502, "The AI provider rejected the request. Check its key, model and quota, or switch provider.")
		}
		if readErr != nil || len(raw) > 2*1024*1024 {
			recordModelAttempt(accountingCtx, input.Provider, model, attempt+1, response.StatusCode, "invalid", "", nil)
			lastError = "The model response was incomplete or too large."
			continue
		}
		var result struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage json.RawMessage `json:"usage"`
		}
		if err = json.Unmarshal(raw, &result); err != nil || len(result.Choices) == 0 {
			recordModelAttempt(accountingCtx, input.Provider, model, attempt+1, response.StatusCode, "invalid", "", result.Usage)
			lastError = "The model returned no exercise content."
			continue
		}
		usageID := recordModelAttempt(accountingCtx, input.Provider, model, attempt+1, response.StatusCode, "invalid", result.Choices[0].FinishReason, result.Usage)
		event := log.Info().Str("provider", input.Provider).Int("attempt", attempt+1).Int("count", input.Count).Str("finish_reason", result.Choices[0].FinishReason)
		if len(result.Usage) > 0 {
			var usage struct {
				Prompt     int `json:"prompt_tokens"`
				Completion int `json:"completion_tokens"`
				Total      int `json:"total_tokens"`
			}
			if json.Unmarshal(result.Usage, &usage) == nil {
				event.Int("prompt_tokens", usage.Prompt).Int("completion_tokens", usage.Completion).Int("total_tokens", usage.Total)
			}
		}
		event.Msg("AI generation response")
		if result.Choices[0].FinishReason == "length" {
			lastError = "AI output was truncated at the token limit. Keep explanations concise."
			continue
		}
		text := strings.TrimSpace(result.Choices[0].Message.Content)
		if strings.HasPrefix(text, "```") {
			text = strings.TrimPrefix(text, "```json")
			text = strings.TrimPrefix(text, "```")
			text = strings.TrimSuffix(strings.TrimSpace(text), "```")
		}
		var output struct {
			Questions []wireQuestion `json:"questions"`
		}
		if err = json.Unmarshal([]byte(text), &output); err != nil {
			lastError = "Return valid JSON with a questions array."
			continue
		}
		questions, validationErr := validateGeneratedQuestions(output.Questions, input, rulesByID, previous)
		if validationErr != nil {
			lastError = validationErr.Error()
			log.Warn().Str("provider", input.Provider).Int("attempt", attempt+1).Str("reason", lastError).Msg("AI batch validation failure")
			continue
		}
		for i := range questions {
			questions[i].ID = NewID()
		}
		acceptModelAttempt(accountingCtx, usageID)
		return questions, nil
	}
	return nil, generationFailure(502, "The model returned an incomplete or invalid exercise set. Please try again, switch provider, or use the question bank.")
}
func validateGeneratedQuestions(raw []wireQuestion, input TrainingInput, rulesByID map[int]generationRule, previous []Exercise) ([]Exercise, error) {
	if len(raw) != input.Count {
		return nil, fmt.Errorf("exactly %d questions are required", input.Count)
	}
	questions := []Exercise{}
	seen := map[string]bool{}
	counts := map[int]int{}
	for index, q := range raw {
		if len(input.scenarioCards) > 0 && q.RuleID != input.ruleOrder[index] {
			return nil, fmt.Errorf("use the ruleId assigned to each questionIndex in scenarioPlan")
		}
		rule, ok := rulesByID[q.RuleID]
		if !ok {
			return nil, fmt.Errorf("use only selected ruleId and sectionId values")
		}
		validSection := false
		for _, s := range rule.Sections {
			if s.SectionID == q.SectionID {
				validSection = true
				break
			}
		}
		if !validSection {
			return nil, fmt.Errorf("use only selected ruleId and sectionId values")
		}
		if utf8.RuneCountInString(q.Sentence) < 12 || utf8.RuneCountInString(q.Sentence) > 500 || len(q.Options) != 4 || q.Answer == nil || *q.Answer < 0 || *q.Answer > 3 || utf8.RuneCountInString(q.Explanation) < 10 || utf8.RuneCountInString(q.Explanation) > 1800 {
			return nil, fmt.Errorf("follow the required question schema, four options and a valid answer index")
		}
		options := map[string]bool{}
		for _, o := range q.Options {
			norm := strings.ToLower(strings.TrimSpace(o))
			if norm == "" || utf8.RuneCountInString(o) > 160 || options[norm] {
				return nil, fmt.Errorf("options must be distinct, nonempty and at most 160 characters")
			}
			options[norm] = true
		}
		if !strings.Contains(q.Sentence, "___") && !selectionInstruction.MatchString(q.Sentence) {
			return nil, fmt.Errorf("each sentence needs a ___ blank or an explicit sentence-selection instruction")
		}
		norm := strings.ToLower(strings.TrimSpace(q.Sentence))
		if seen[norm] {
			return nil, fmt.Errorf("all questions must be distinct")
		}
		seen[norm] = true
		counts[q.RuleID]++
		question := Exercise{RuleID: q.RuleID, SectionID: q.SectionID, Sentence: q.Sentence, Options: q.Options, Answer: *q.Answer, Explanation: q.Explanation, Structure: q.Structure}
		normalizeStructureSeparators(question.Structure)
		if err := validateSentenceStructure(question); err != nil {
			return nil, fmt.Errorf("question %d: %w", index+1, err)
		}
		questions = append(questions, question)
	}
	if err := assertExerciseDiversity(append(append([]Exercise{}, previous...), questions...)); err != nil {
		return nil, err
	}
	for _, item := range input.Allocation {
		if counts[item.RuleID] != item.Count {
			return nil, fmt.Errorf("follow questionAllocation exactly for each selected rule")
		}
	}
	return questions, nil
}

var selectionInstruction = regexp.MustCompile(`(?i)choose|which|correct`)
