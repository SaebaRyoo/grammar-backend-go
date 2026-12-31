package grammar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
)

const (
	maxQuestionAttempts = 4
	maxResumedAttempts  = 2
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

var errMissingVocabulary = errors.New("use at least one assigned vocabulary item verbatim in the correct completed sentence")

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
	job        questionJob
	retry      bool
	reminder   string
	rejected   *rejectedQuestion
	rejections int
	question   Exercise
	err        error
}

// A short critical section protects the session's diversity check. Do not
// hold it during network I/O. A candidate joins this set only after review.
type questionSet struct {
	mu           sync.Mutex
	examples     []string
	fingerprints []string
	stems        map[string]bool
	seen         map[string]bool // Exact completed examples previously delivered to this learner.
}

func newQuestionSet(previous []Exercise) *questionSet {
	set := &questionSet{stems: map[string]bool{}}
	for _, q := range previous {
		set.add(q)
	}
	return set
}

func (set *questionSet) add(q Exercise) {
	set.examples = append(set.examples, completedExample(q))
	set.fingerprints = append(set.fingerprints, exampleFingerprint(q))
	if strings.Contains(q.Sentence, "___") {
		set.stems[strings.ToLower(strings.TrimSpace(q.Sentence))] = true
	}
}

func (set *questionSet) examplesToAvoid() []string {
	set.mu.Lock()
	defer set.mu.Unlock()
	// Only shorten the model input. All fingerprints and stems remain active.
	start := max(0, len(set.examples)-maxPromptExamples)
	return append([]string{}, set.examples[start:]...)
}

func (set *questionSet) distinct(q Exercise, commit bool) bool {
	fingerprint := exampleFingerprint(q)
	set.mu.Lock()
	defer set.mu.Unlock()
	if set.stems[strings.ToLower(strings.TrimSpace(q.Sentence))] || (len(set.seen) > 0 && set.seen[exampleKey(q)]) {
		return false
	}
	for _, other := range set.fingerprints {
		if similarExamples(fingerprint, other) {
			return false
		}
	}
	if commit {
		set.add(q)
	}
	return true
}

// Only a new gap draft may contain reserve choices. Archived and delivered
// exercises must always have exactly four options.
func (job questionJob) validate(raw wireQuestion) (Exercise, error) {
	return job.validateOptions(raw, false)
}

func (job questionJob) validateOptions(raw wireQuestion, draft bool) (Exercise, error) {
	if raw.QuestionIndex == nil || *raw.QuestionIndex != job.scene.QuestionIndex {
		return Exercise{}, fmt.Errorf("preserve the assigned questionIndex %d", job.scene.QuestionIndex)
	}
	if raw.RuleID != job.lesson.RuleID || raw.SectionID != job.lesson.Sections[0].SectionID {
		return Exercise{}, fmt.Errorf("preserve the supplied ruleId and sectionId")
	}
	maxOptions := 4
	if draft && strings.Count(raw.Sentence, "___") == 1 {
		maxOptions = 6
	}
	if utf8.RuneCountInString(raw.Sentence) < 12 || utf8.RuneCountInString(raw.Sentence) > 500 || len(raw.Options) < 4 || len(raw.Options) > maxOptions || raw.Answer == nil || *raw.Answer < 0 || *raw.Answer >= len(raw.Options) || utf8.RuneCountInString(raw.Explanation) < 10 || utf8.RuneCountInString(raw.Explanation) > 1800 {
		return Exercise{}, fmt.Errorf("follow the question schema with %d options and a zero-based answer index", maxOptions)
	}
	options := map[string]bool{}
	for _, o := range raw.Options {
		norm := strings.ToLower(strings.TrimSpace(o))
		if norm == "" || utf8.RuneCountInString(o) > 160 || options[norm] {
			return Exercise{}, fmt.Errorf("options must be distinct, nonempty and at most 160 characters")
		}
		options[norm] = true
	}
	if n := strings.Count(raw.Sentence, "___"); n > 1 || n == 0 && !selectionInstruction.MatchString(raw.Sentence) {
		return Exercise{}, fmt.Errorf("use exactly one ___ blank or an explicit sentence-selection instruction")
	}
	q := Exercise{RuleID: raw.RuleID, SectionID: raw.SectionID, Sentence: raw.Sentence, Options: raw.Options, Answer: *raw.Answer, Explanation: raw.Explanation, Structure: raw.Structure}
	if job.requiresVocabulary() && !usesVocabulary(completedExample(q), job.scene.Vocabulary) {
		return Exercise{}, fmt.Errorf("%w: %s. Put it in the visible context if the blank tests an inflected form", errMissingVocabulary, strings.Join(job.scene.Vocabulary, ", "))
	}
	return q, nil
}

const duplicateFeedback = "The sentence repeats another example. Choose a different event, action and sentence frame, not just new names or numbers."

// One draft attempt per position. Only an approved exercise moves to
// slot.question. Content failures get a rewrite, review failures defer the slot.
type questionDraft struct {
	slot              *questionResult
	raw               wireQuestion
	question          Exercise
	feedback          string
	missingVocabulary bool
	structureIssue    string
	reviewCorrection  string
	contentApproved   bool
}

func (slot *questionResult) index() int { return slot.job.scene.QuestionIndex }

func (slot *questionResult) attemptLimit() int {
	if slot.retry {
		return maxResumedAttempts
	}
	return maxQuestionAttempts
}

// Remove duplicate reserve choices before review. Keep the exact keyed
// wording even if an earlier candidate differs only in case or whitespace.
// The remaining options still require the full schema and content checks.
func (raw *wireQuestion) deduplicateCandidates() {
	if len(raw.Options) <= 4 || len(raw.Options) > 6 || strings.Count(raw.Sentence, "___") != 1 ||
		raw.Answer == nil || *raw.Answer < 0 || *raw.Answer >= len(raw.Options) {
		return
	}
	key := *raw.Answer
	seen := map[string]bool{normalizedQuestion(raw.Options[key]): true}
	options := make([]string, 0, len(raw.Options))
	answer := 0
	for i, option := range raw.Options {
		norm := normalizedQuestion(option)
		if i == key {
			answer = len(options)
		} else if seen[norm] || norm == "" {
			continue
		}
		options = append(options, option)
		seen[norm] = true
	}
	raw.Options, raw.Answer = options, &answer
}

func (slot *questionResult) decodeDraft(entry json.RawMessage, set *questionSet) *questionDraft {
	// An invalid structure can be repaired by the reviewer independently.
	var item struct {
		wireQuestion
		Structure json.RawMessage `json:"structure"`
		Segments  json.RawMessage `json:"segments"`
	}
	if len(entry) == 0 || json.Unmarshal(entry, &item) != nil {
		slot.reminder = "Return exactly one valid question with this questionIndex in the questions array."
		return nil
	}
	slot.reminder = ""
	raw := item.wireQuestion
	raw.deduplicateCandidates()
	q, err := slot.job.validateOptions(raw, true)
	if err != nil && !errors.Is(err, errMissingVocabulary) {
		slot.reminder = err.Error()
		return nil
	}
	draft := &questionDraft{slot: slot, raw: raw, question: q}
	switch {
	case err != nil:
		draft.missingVocabulary = true
		draft.feedback = err.Error()
	case !set.distinct(q, false):
		draft.feedback = duplicateFeedback
	default:
		// Invalid annotations need not invalidate an otherwise useful draft.
		if len(item.Segments) > 0 && string(item.Segments) != "null" {
			draft.question.Structure = questionSegments(q, item.Segments)
		} else if json.Unmarshal(item.Structure, &draft.question.Structure) != nil {
			draft.question.Structure = nil
		}
		if problem := prepareQuestionStructure(&draft.question); problem != nil {
			draft.question.Structure = nil
			draft.structureIssue = problem.Error()
		}
	}
	return draft
}

func (d *questionDraft) reject(catalog vocabularyCatalog, attempt int) {
	s := d.slot
	d.raw.Structure = nil
	s.rejected = &rejectedQuestion{Index: s.index(), Question: d.raw, Feedback: d.feedback}
	s.rejections++
	rejections := s.rejections
	if s.retry && d.missingVocabulary {
		// Keep the original assignment first. Preserve the optional last
		// attempt for an already deferred vocabulary failure.
		rejections = 3
	}
	if attempt < s.attemptLimit() && s.job.retryVocabulary(catalog, rejections) {
		// Discard demands for the old vocabulary, but keep review and
		// diversity feedback across word substitutions.
		if d.missingVocabulary {
			s.rejected = nil
		}
		log.Info().Int("question", s.index()+1).Int("attempt", attempt+1).Bool("optional", s.job.optionalVocabulary).Msg("AI question vocabulary adjusted")
	}
}

func (g *Generator) generateQuestions(ctx context.Context, endpoint modelEndpoint, pending []*questionResult, set *questionSet, attempt int) {
	for ; len(pending) > 0; attempt++ {
		// Mixed groups, truncation and transport errors share the same per-slot budget.
		pending = slices.DeleteFunc(pending, func(slot *questionResult) bool {
			if attempt <= slot.attemptLimit() {
				return false
			}
			log.Warn().Str("provider", endpoint.provider).Int("question", slot.index()+1).Int("attempts", slot.attemptLimit()).Msg("AI question deferred")
			slot.err = &APIError{Status: 502, Code: "AI_QUESTION_RETRY", Message: "本轮没有新题通过检查，已停止重试。 / No new question passed all checks."}
			return true
		})
		if len(pending) == 0 {
			return
		}
		if err := ctx.Err(); err != nil {
			for _, slot := range pending {
				slot.err = err
			}
			return
		}
		request := draftRequestFor(pending, set.examplesToAvoid(), attempt)
		reply, err := g.callModel(ctx, endpoint, request)
		if err != nil {
			if !retryableModelError(err) {
				for _, slot := range pending {
					slot.err = err
				}
				return
			}
			for _, slot := range pending {
				slot.reminder = err.Error()
			}
			if errors.Is(err, errModelTruncated) && len(pending) > 1 && attempt < maxQuestionAttempts {
				retryIndividually(pending, func(one []*questionResult) {
					g.generateQuestions(ctx, endpoint, one, set, attempt+1)
				})
				return
			}
			continue
		}
		entries := indexedEntries(reply.text, "questions")
		drafts := make([]*questionDraft, len(pending))
		var ready []*questionDraft
		for i, slot := range pending {
			d := slot.decodeDraft(entries[slot.index()], set)
			drafts[i] = d
			if d != nil && d.feedback == "" {
				ready = append(ready, d)
			}
		}
		g.reviewQuestions(ctx, endpoint, ready, set, 1)
		var next []*questionResult
		var issues []reviewIssue
		for i, slot := range pending {
			if slot.question.ID != "" {
				continue
			}
			reason := slot.reminder
			if slot.err != nil {
				reason = "Content review could not be completed."
			} else {
				if d := drafts[i]; d != nil {
					reason = d.feedback
					d.reject(g.Vocabulary, attempt)
				}
				next = append(next, slot)
			}
			issues = append(issues, reviewIssue{Index: slot.index(), Reason: reason})
			log.Warn().Str("provider", endpoint.provider).Int("question", slot.index()+1).Int("attempt", attempt).Msg("AI question rejected")
		}
		finishQuestionCall(ctx, reply.usageID, len(pending), issues)
		pending = next
	}
}
