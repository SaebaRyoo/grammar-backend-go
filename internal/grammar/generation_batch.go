package grammar

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
)

const (
	questionBatchSize = 3
	maxPromptExamples = 4
)

type draftAssignment struct {
	plannedScenario
	SectionID          string `json:"sectionId"`
	VocabularyOptional bool   `json:"vocabularyOptional,omitempty"`
	ValidationReminder string `json:"validationReminder,omitempty"`
}

// Jobs pin one section each. Send a shared section only once, keeping the
// original per-position assignments intact for validation and later retries.
type batchLessons []generationRule

func (lessons *batchLessons) add(lesson generationRule) {
	for i, existing := range *lessons {
		if existing.RuleID == lesson.RuleID {
			section := lesson.Sections[0]
			for _, s := range existing.Sections {
				if s.SectionID == section.SectionID {
					return
				}
			}
			(*lessons)[i].Sections = append(existing.Sections, section)
			return
		}
	}
	lesson.Sections = slices.Clone(lesson.Sections)
	*lessons = append(*lessons, lesson)
}

func draftRequestFor(pending []*questionResult, examples []string, attempt int) modelRequest {
	var lessons batchLessons
	var labels []string
	var assignments []draftAssignment
	var rejected []rejectedQuestion
	var required, optional bool
	for _, slot := range pending {
		job := slot.job
		lessons.add(job.lesson)
		label := job.scene.Scene + ": " + job.label
		if !slices.Contains(labels, label) {
			labels = append(labels, label)
		}
		reminder := slot.reminder
		if slot.retry && attempt == 1 {
			reminder = "Earlier attempts failed. Use a new, short sentence frame targeting the assigned section directly. Make the required meaning explicit to the learner."
		}
		assignments = append(assignments, draftAssignment{
			plannedScenario: job.scene, SectionID: job.lesson.Sections[0].SectionID,
			VocabularyOptional: !job.requiresVocabulary(), ValidationReminder: reminder,
		})
		if job.requiresVocabulary() {
			required = true
		} else {
			optional = true
		}
		if slot.rejected != nil {
			rejected = append(rejected, *slot.rejected)
		}
	}
	data := map[string]any{
		"scenario": strings.Join(labels, "\n"), "scenarioPlan": assignments,
		"lessons": lessons, "previousExamplesToAvoid": examples,
	}
	var vocabulary []string
	if required {
		vocabulary = append(vocabulary, requiredVocabularyPrompt)
	}
	if optional {
		vocabulary = append(vocabulary, optionalVocabularyPrompt)
	}
	prompt := fmt.Sprintf(generationPrompt, strings.Join(vocabulary, " "))
	if len(rejected) > 0 {
		data["rejectedQuestions"] = rejected
		prompt += repairGenerationInstructions
	}
	return modelRequest{purpose: "generation", attempt: attempt, prompt: prompt, data: data, tokens: 2700 * len(pending)}
}

// Decode each entry separately so a type error in one item doesn't invalidate
// its siblings. Missing, duplicate and unknown indices can never fill a slot.
func indexedEntries(text, field string) map[int]json.RawMessage {
	var envelope map[string]json.RawMessage
	var entries []json.RawMessage
	if json.Unmarshal([]byte(text), &envelope) != nil || json.Unmarshal(envelope[field], &entries) != nil {
		return nil
	}
	byIndex := make(map[int]json.RawMessage, len(entries))
	for _, entry := range entries {
		var header struct {
			Index *int `json:"questionIndex"`
		}
		if json.Unmarshal(entry, &header) != nil || header.Index == nil {
			continue
		}
		index := *header.Index
		if _, exists := byIndex[index]; exists {
			byIndex[index] = nil
		} else {
			byIndex[index] = entry
		}
	}
	return byIndex
}

// A mixed response incurs one provider charge. Keep per-slot diagnostics
// even when other entries from the same call were delivered.
func finishQuestionCall(ctx context.Context, id string, count int, issues []reviewIssue) {
	if len(issues) > 0 {
		details, _ := json.Marshal(issues)
		rejectModelAttempt(ctx, id, string(details))
	}
	if len(issues) < count {
		acceptModelAttempt(ctx, id)
	}
}

// A truncated response cannot be safely decoded. Retry smaller requests
// within the same attempt budget and the existing five-slot concurrency gate.
func retryIndividually[T any](pending []T, retry func([]T)) {
	var wg sync.WaitGroup
	for one := range slices.Chunk(pending, 1) {
		wg.Go(func() { retry(one) })
	}
	wg.Wait()
}
