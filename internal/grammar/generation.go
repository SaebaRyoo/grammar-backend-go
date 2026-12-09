package grammar

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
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
	QuestionIndex *int               `json:"questionIndex,omitempty"`
	RuleID        int                `json:"ruleId"`
	SectionID     string             `json:"sectionId"`
	Sentence      string             `json:"sentence"`
	Options       []string           `json:"options"`
	Answer        *int               `json:"answer"`
	Explanation   string             `json:"explanation"`
	Structure     *SentenceStructure `json:"structure"`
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
	endpoint, err := g.endpoint(input.Provider)
	if err != nil {
		return nil, err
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
	lastError := "The model did not return a valid exercise set."
	var candidates []wireQuestion
	var issues []reviewIssue
	for attempt := 1; attempt <= 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data := map[string]any{"scenario": scenario, "scenarioPlan": scenarioPlan, "lessons": lessons, "questionAllocation": input.Allocation, "previousExamplesToAvoid": examples}
		count := input.Count
		prompt := generationPrompt(count)
		if len(issues) > 0 {
			count = len(issues)
			data = repairGenerationData(scenario, scenarioPlan, lessons, candidates, issues, examples)
			prompt = generationPrompt(count) + repairGenerationInstructions
		} else if attempt > 1 {
			data["validationReminder"] = lastError
		}
		reply, err := g.callModel(ctx, endpoint, modelRequest{
			purpose: "generation", attempt: attempt, prompt: prompt,
			data: data, tokens: min(16000, 1200+count*1500),
		})
		if err != nil {
			if !retryableModelError(err) {
				return nil, err
			}
			lastError = err.Error()
			continue
		}
		var output struct {
			Questions []wireQuestion `json:"questions"`
		}
		if err := json.Unmarshal([]byte(reply.text), &output); err != nil {
			lastError = "Return valid JSON with a questions array."
			rejectModelAttempt(ctx, reply.usageID, lastError)
			continue
		}
		indices := make([]int, input.Count)
		for i := range indices {
			indices[i] = i
		}
		if len(issues) > 0 {
			merged, err := mergeQuestionRepairs(candidates, output.Questions, issues)
			if err != nil {
				lastError = err.Error()
				rejectModelAttempt(ctx, reply.usageID, lastError)
				continue
			}
			candidates = merged
			indices = indices[:0]
			for _, issue := range issues {
				indices = append(indices, issue.Index)
			}
		} else {
			candidates = output.Questions
		}
		questions, validationErr := validateGeneratedQuestions(candidates, input, rulesByID, previous)
		if validationErr != nil {
			lastError = validationErr.Error()
			rejectModelAttempt(ctx, reply.usageID, lastError)
			log.Warn().Str("provider", input.Provider).Int("attempt", attempt).Str("reason", lastError).Msg("AI batch validation failure")
			continue
		}
		issues, err = g.reviewQuestions(ctx, endpoint, lessons, questions, indices)
		if err != nil {
			rejectModelAttempt(ctx, reply.usageID, "Content review could not be completed.")
			return nil, err
		}
		if len(issues) > 0 {
			lastError = "The content reviewer rejected one or more exercises."
			details, _ := json.Marshal(issues)
			rejectModelAttempt(ctx, reply.usageID, string(details))
			if len(issues) < len(indices) {
				acceptModelAttempt(ctx, reply.usageID)
			}
			log.Warn().Str("provider", input.Provider).Int("attempt", attempt).Int("batch_start", len(previous)).Int("rejected", len(issues)).Msg("AI exercise content rejected")
			continue
		}
		for i := range questions {
			questions[i].ID = NewID()
		}
		acceptModelAttempt(ctx, reply.usageID)
		return questions, nil
	}
	log.Error().Str("provider", input.Provider).Int("batch_start", len(previous)).Str("reason", lastError).Msg("AI batch generation exhausted")
	return nil, generationFailure(502, "The model could not produce an exercise set that passed content review. Please try again or switch provider.")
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
		if strings.Count(q.Sentence, "___") > 1 {
			return nil, fmt.Errorf("a fill-in question must contain exactly one ___ blank")
		}
		norm := strings.ToLower(strings.TrimSpace(q.Sentence))
		if seen[norm] {
			return nil, fmt.Errorf("all questions must be distinct")
		}
		seen[norm] = true
		counts[q.RuleID]++
		question := Exercise{RuleID: q.RuleID, SectionID: q.SectionID, Sentence: q.Sentence, Options: q.Options, Answer: *q.Answer, Explanation: q.Explanation, Structure: q.Structure}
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
	// Structure is an optional reading aid. Keep the validated exercise usable
	// when its annotations cannot safely quote the source.
	for index := range questions {
		question := &questions[index]
		normalizeStructureSeparators(question.Structure)
		if err := validateSentenceStructure(*question); err != nil {
			log.Warn().
				Str("provider", input.Provider).
				Int("batch_start", len(previous)).
				Int("question", index+1).
				Str("reason", err.Error()).
				Msg("AI structure annotation omitted")
			question.Structure = nil
		}
	}
	return questions, nil
}

var selectionInstruction = regexp.MustCompile(`(?i)choose|which|correct`)
