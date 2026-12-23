package grammar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

const (
	maxQuestionAttempts = 4
	questionOptionCount = 4 // The training API and the stored answer index use four choices.
)

// Offline generators without a Server retain a shared limit. The API sets
// its own gate and reserves capacity across replicas before dispatch.
var exerciseRequests = make(chan struct{}, 5)

type questionJob struct {
	lesson             generationRule
	scene              plannedScenario
	label              string
	optionalVocabulary bool
}

var errMissingVocabulary = errors.New("use one assigned vocabulary item or a recognized inflection in the correct completed sentence")

func (job questionJob) requiresVocabulary() bool {
	return !job.optionalVocabulary && job.scene.Scene != "custom" && len(job.scene.Vocabulary) > 0
}

// The first rewrite gets a chance to use the assigned words. Escalate only
// after rejected drafts, never for transport errors or malformed responses.
func (job *questionJob) retryVocabulary(catalog vocabularyCatalog, rejections int) bool {
	if !job.requiresVocabulary() {
		return false
	}
	switch rejections {
	case 2:
		words := catalog.replacementWords(job.scene.Scene, job.lesson.Level, job.scene.Vocabulary)
		if len(words) == 0 {
			return false
		}
		job.scene.Vocabulary = words
	case 3:
		job.optionalVocabulary = true
	default:
		return false
	}
	return true
}

type questionResult struct {
	question Exercise
	err      error
}

// Check the wire contract and the frozen assignment. Language quality is
// evaluated in context by the independent reviewer, even for very short stems.
func (job questionJob) validate(raw wireQuestion, glossary sentenceGlossary) (Exercise, error) {
	if raw.QuestionIndex != nil && *raw.QuestionIndex != job.scene.QuestionIndex {
		return Exercise{}, fmt.Errorf("preserve the assigned questionIndex %d", job.scene.QuestionIndex)
	}
	if raw.RuleID != job.lesson.RuleID || raw.SectionID != job.lesson.Sections[0].SectionID {
		return Exercise{}, fmt.Errorf("preserve the supplied ruleId and sectionId")
	}
	if len(raw.Options) != questionOptionCount || raw.Answer == nil || *raw.Answer < 0 || *raw.Answer >= len(raw.Options) {
		return Exercise{}, fmt.Errorf("supply four options and a valid zero-based answer index")
	}
	if strings.TrimSpace(raw.Sentence) == "" || utf8.RuneCountInString(raw.Sentence) > 500 {
		return Exercise{}, fmt.Errorf("supply a nonempty question of at most 500 characters")
	}
	if strings.TrimSpace(raw.Explanation) == "" || utf8.RuneCountInString(raw.Explanation) > 1800 {
		return Exercise{}, fmt.Errorf("supply a nonempty explanation of at most 1800 characters")
	}
	if strings.Contains(raw.Sentence, "_") && !singleGap(raw.Sentence) {
		return Exercise{}, fmt.Errorf("use exactly one ___ gap or no gap for a sentence-selection instruction")
	}
	options := map[string]bool{}
	for _, o := range raw.Options {
		norm := wordNorm(o)
		if norm == "" || utf8.RuneCountInString(o) > 160 || options[norm] || strings.Contains(o, "___") {
			return Exercise{}, fmt.Errorf("options must be distinct, nonempty, without gaps and at most 160 characters")
		}
		options[norm] = true
	}
	q := Exercise{RuleID: raw.RuleID, SectionID: raw.SectionID, Sentence: raw.Sentence, Options: raw.Options, Answer: *raw.Answer, Explanation: raw.Explanation, Structure: raw.Structure}
	if job.requiresVocabulary() && !glossary.usesAssignedWord(completedExample(q), job.scene.Vocabulary) {
		return Exercise{}, fmt.Errorf("%w: %s. If needed, use the given form in the visible context", errMissingVocabulary, strings.Join(job.scene.Vocabulary, ", "))
	}
	return q, nil
}

const duplicateFeedback = "The sentence repeats another example. Choose a different event, action and sentence frame, not just new names or numbers."

func (g *Generator) generateQuestion(ctx context.Context, endpoint modelEndpoint, job questionJob, set *questionSet) (Exercise, error) {
	index := job.scene.QuestionIndex
	var rejected *rejectedQuestion
	rejections := 0
	reminder := ""
	for attempt := 1; attempt <= maxQuestionAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return Exercise{}, err
		}
		data := map[string]any{
			"rubric":                  questionRubric,
			"scenario":                job.scene.Scene + ": " + job.label,
			"scenarioPlan":            []plannedScenario{job.scene},
			"lessons":                 []generationRule{job.lesson},
			"questionAllocation":      []RuleAllocation{{RuleID: job.lesson.RuleID, Count: 1}},
			"previousExamplesToAvoid": set.examplesToAvoid(),
		}
		vocabularyPrompt := optionalVocabularyPrompt
		if job.requiresVocabulary() {
			vocabularyPrompt = requiredVocabularyPrompt
		}
		prompt := fmt.Sprintf(generationPrompt, vocabularyPrompt, index, job.lesson.RuleID, job.lesson.Sections[0].SectionID)
		if rejected != nil {
			data["rejectedQuestions"] = []rejectedQuestion{*rejected}
			prompt += repairGenerationInstructions
		}
		if reminder != "" {
			data["validationReminder"] = reminder
		}
		reply, err := g.callModel(ctx, endpoint, modelRequest{purpose: "generation", attempt: attempt, prompt: prompt, data: data, tokens: 2700})
		if err != nil {
			if !retryableModelError(err) {
				return Exercise{}, err
			}
			reminder = err.Error()
			continue
		}
		// An incorrectly shaped structure can be rebuilt by the reviewer
		// without paying for another draft or changing the grammar question.
		var output struct {
			Questions []struct {
				wireQuestion
				Structure json.RawMessage `json:"structure"`
			} `json:"questions"`
		}
		if err := json.Unmarshal([]byte(reply.text), &output); err != nil || len(output.Questions) != 1 {
			reminder = "Return valid JSON with exactly one entry in the questions array."
			rejectModelAttempt(ctx, reply.usageID, reminder)
			continue
		}
		draft := output.Questions[0]
		raw := draft.wireQuestion
		if err := json.Unmarshal(draft.Structure, &raw.Structure); err != nil {
			raw.Structure = nil
		}
		q, invalid := job.validate(raw, g.glossary)
		reminder = ""
		stage := "validation"
		var reviewID string
		if invalid != nil {
			reminder = invalid.Error()
		} else if examples, distinct := set.beginReview(&q); !distinct {
			reminder = duplicateFeedback
		} else {
			stage = "review"
			feedback, id, err := g.reviewQuestion(ctx, endpoint, job, &q, examples)
			accepted := set.finishReview(&q, err == nil && feedback == "")
			if err != nil {
				rejectModelAttempt(ctx, reply.usageID, "Content review could not be completed.")
				return Exercise{}, err
			}
			reminder, reviewID = feedback, id
			if reminder == "" && !accepted {
				stage = "diversity"
				reminder = duplicateFeedback
			}
		}
		if reminder != "" {
			// Keep the latest feedback per position, not a growing transcript.
			reason := reviewIssue{Index: index, Reason: reminder}
			details, _ := json.Marshal([]reviewIssue{reason})
			rejectModelAttempt(ctx, reply.usageID, string(details))
			log.Warn().Str("provider", endpoint.provider).Int("question", index+1).Int("attempt", attempt).Str("stage", stage).Msg("AI question rejected")
			raw.Structure = nil
			rejected = &rejectedQuestion{Index: index, Question: raw, Feedback: reminder}
			if attempt < maxQuestionAttempts && (invalid == nil || errors.Is(invalid, errMissingVocabulary)) {
				rejections++
				if job.retryVocabulary(g.Vocabulary, rejections) {
					// A failed word check demands the old list. Keep
					// review and diversity feedback, but drop that stale demand.
					if invalid != nil {
						rejected = nil
					}
					log.Info().Int("question", index+1).Int("attempt", attempt+1).Bool("optional", job.optionalVocabulary).Msg("AI question vocabulary adjusted")
				}
			}
			reminder = ""
			continue
		}
		q.shuffleOptions()
		q.ID = NewID()
		acceptModelAttempt(ctx, reply.usageID)
		acceptModelAttempt(ctx, reviewID)
		return q, nil
	}
	log.Warn().Str("provider", endpoint.provider).Int("question", index+1).Int("attempts", maxQuestionAttempts).Msg("AI question deferred")
	return Exercise{}, &APIError{Status: 502, Code: "AI_QUESTION_RETRY", Message: "No new question passed all checks. Please retry to continue."}
}
