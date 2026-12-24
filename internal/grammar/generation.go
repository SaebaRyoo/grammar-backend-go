package grammar

import (
	"context"
	"math/rand/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

type Generator struct {
	WordSources []wordSource
	glossary    sentenceGlossary
	requests    chan struct{}
	Content     *Content
	Vocabulary  vocabularyCatalog
	Config      Config
	Client      *http.Client
	Bank        *questionBank
}

func generationFailure(status int, message string) error {
	return &APIError{Status: status, Message: message}
}

// A result contains only fully checked exercises. Remaining contains the
// original session positions still owed, including any holes from retries.
type generatedBatch struct {
	questions  []Exercise
	remaining  []int
	vocabulary []VocabularyUnit
}

// Shuffle each new exercise once, after validation and before persistence.
// Only sentence-selection questions have annotations attached to options.
func (q *Exercise) shuffleOptions() {
	correct := q.Options[q.Answer]
	rand.Shuffle(len(q.Options), func(i, j int) {
		q.Options[i], q.Options[j] = q.Options[j], q.Options[i]
		if q.Structure != nil && len(q.Structure.Options) == len(q.Options) {
			parts := q.Structure.Options
			parts[i], parts[j] = parts[j], parts[i]
		}
	})
	q.Answer = slices.Index(q.Options, correct)
}

func (g *Generator) Generate(ctx context.Context, input TrainingInput) ([]Exercise, error) {
	result, err := g.generatePlanned(ctx, input, nil, nil, input.Count)
	return result.questions, err
}

func (g *Generator) GenerateInitial(ctx context.Context, input TrainingInput) ([]Exercise, error) {
	result, err := g.generatePlanned(ctx, input, nil, nil, 5)
	return result.questions, err
}

func (g *Generator) GenerateNext(ctx context.Context, input TrainingInput, previous []Exercise) ([]Exercise, error) {
	result, err := g.generatePlanned(ctx, input, previous, nil, 5)
	return result.questions, err
}

// Do not infer the planned position of a question from its display position:
// an earlier question may still need a rewrite when a later one is ready.
func remainingPositions(order []int, previous []Exercise, remaining []int) ([]int, error) {
	bad := func() ([]int, error) {
		return nil, generationFailure(409, "The saved questions no longer match the original grammar plan.")
	}
	if len(previous) > len(order) {
		return bad()
	}
	if remaining == nil {
		// Existing sessions created before per-question retries only ever
		// persisted complete groups of five (and a final short group).
		if len(previous) != len(order) && len(previous)%5 != 0 {
			return bad()
		}
		remaining = make([]int, len(order)-len(previous))
		for i := range remaining {
			remaining[i] = len(previous) + i
		}
	}
	if len(previous)+len(remaining) != len(order) {
		return bad()
	}
	counts := make(map[int]int)
	for _, rule := range order {
		counts[rule]++
	}
	for i, position := range remaining {
		if position < 0 || position >= len(order) || i > 0 && position <= remaining[i-1] {
			return bad()
		}
		counts[order[position]]--
	}
	for _, q := range previous {
		counts[q.RuleID]--
		if counts[q.RuleID] < 0 {
			return bad()
		}
	}
	return remaining, nil
}

func (g *Generator) generatePlanned(ctx context.Context, input TrainingInput, previous []Exercise, remaining []int, limit int) (generatedBatch, error) {
	if g.Content == nil {
		return generatedBatch{}, generationFailure(503, "Lesson content is not available.")
	}
	if err := ctx.Err(); err != nil {
		return generatedBatch{}, err
	}
	if input.Provider == "bank" {
		if len(previous) > 0 {
			return generatedBatch{}, generationFailure(409, "Question-bank sessions are generated completely at the start.")
		}
		questions, err := g.generateBank(input)
		return generatedBatch{questions: questions}, err
	}
	if err := g.prepareVocabulary(&input); err != nil {
		return generatedBatch{}, err
	}
	order, err := planQuestionOrder(input)
	if err != nil {
		return generatedBatch{}, generationFailure(400, err.Error())
	}
	pending, err := remainingPositions(order, previous, remaining)
	if err != nil || len(pending) == 0 {
		return generatedBatch{}, err
	}
	endpoint, err := g.endpoint(input.Provider)
	if err != nil {
		return generatedBatch{}, err
	}
	input.ruleOrder = order
	_, scenarios, err := scenarioPromptData(input, 0)
	if err != nil {
		return generatedBatch{}, err
	}
	lessons := map[int]generationRule{}
	for _, r := range g.Content.Rules {
		if slices.Contains(input.RuleIDs, r.ID) {
			lessons[r.ID] = generationRule{RuleID: r.ID, Title: r.Title, Level: r.Level, Sections: selectedSections(input, r)}
		}
	}
	// Pin one selected section per position. All retries and future refills
	// recompute the same rotation from the original, frozen rule order.
	rounds := map[int]int{}
	jobs := make([]questionJob, len(order))
	for position, id := range order {
		lesson, ok := lessons[id]
		if !ok {
			return generatedBatch{}, generationFailure(400, "Unknown grammar rule.")
		}
		if len(lesson.Sections) == 0 {
			return generatedBatch{}, generationFailure(400, "Choose at least one section for every rule.")
		}
		section := lesson.Sections[rounds[id]%len(lesson.Sections)]
		rounds[id]++
		lesson.Sections = []generationSection{section}
		scene := scenarios[position]
		scene.RuleID = id
		label := sceneLabel(scene.Scene)
		if scene.Scene == "custom" {
			label = strings.TrimSpace(input.CustomScene)
		}
		jobs[position] = questionJob{lesson: lesson, scene: scene, label: label}
	}
	// HTTP requests schedule up to five jobs. The offline Generate helper
	// can run several windows, without spawning one worker per course.
	n := min(limit, len(pending))
	state := newQuestionSet(previous)
	result := generatedBatch{vocabulary: input.vocabulary}
	var firstErr error
	for start := 0; start < n; start += 5 {
		window := pending[start:min(n, start+5)]
		results := make([]questionResult, len(window))
		// A provider stall or multiple slow rewrites must leave time to
		// commit the questions that passed before the client times out.
		windowCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		var wg sync.WaitGroup
		for i, position := range window {
			wg.Go(func() {
				results[i].question, results[i].err = g.generateQuestion(windowCtx, endpoint, jobs[position], state)
			})
		}
		wg.Wait()
		timedOut := windowCtx.Err() == context.DeadlineExceeded
		cancel()
		if err := ctx.Err(); err != nil {
			return generatedBatch{}, err
		}
		if timedOut && firstErr == nil {
			firstErr = generationFailure(502, "The AI request timed out. Please retry to continue.")
		}
		// Completion order must never determine the learner's question order.
		for i, slot := range results {
			if slot.err != nil {
				if firstErr == nil {
					firstErr = slot.err
				}
				result.remaining = append(result.remaining, window[i])
			} else {
				result.questions = append(result.questions, slot.question)
			}
		}
	}
	if len(result.questions) == 0 && firstErr != nil {
		return generatedBatch{}, firstErr
	}
	result.remaining = append(result.remaining, pending[n:]...)
	return result, nil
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

var selectionInstruction = regexp.MustCompile(`(?i)choose|which|correct`)
