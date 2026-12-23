package grammar

import (
	"cmp"
	"slices"
	"strings"
	"sync"
)

func wordNorm(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(s, "’", "'")), " "))
}

func singleGap(text string) bool {
	return strings.Contains(text, "___") && strings.Count(text, "_") == 3 && strings.TrimSpace(text) != "___"
}

func completedExample(q Exercise) string {
	if q.Answer < 0 || q.Answer >= len(q.Options) {
		return q.Sentence
	}
	if strings.Contains(q.Sentence, "___") {
		return strings.Replace(q.Sentence, "___", q.Options[q.Answer], 1)
	}
	return q.Options[q.Answer]
}

func sequenceSimilarity(a, b []string) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	previous, current := make([]int, len(b)+1), make([]int, len(b)+1)
	for i := range previous {
		previous[i] = i
	}
	for i := 1; i <= len(a); i++ {
		current[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}
			current[j] = min(current[j-1]+1, previous[j]+1, previous[j-1]+cost)
		}
		previous, current = current, previous
	}
	return 1 - float64(previous[len(b)])/float64(max(len(a), len(b), 1))
}

// Similarity selects context for the reviewer. Even a one-word change can
// describe a different event, so no score by itself rejects a question.
func comparisonExamples(sentence string, examples []string) []string {
	const limit = 4
	if len(examples) <= limit {
		return examples
	}
	words := strings.Fields(lexicalText(sentence))
	scores := make(map[string]float64, len(examples))
	for _, example := range examples {
		scores[example] = sequenceSimilarity(words, strings.Fields(lexicalText(example)))
	}
	slices.SortStableFunc(examples, func(a, b string) int {
		return cmp.Compare(scores[b], scores[a])
	})
	return examples[:limit]
}

type questionSet struct {
	mu       sync.Mutex
	examples []string
	seen     map[string]bool
	pending  map[*Exercise]string
}

func newQuestionSet(previous []Exercise) *questionSet {
	set := &questionSet{seen: map[string]bool{}, pending: map[*Exercise]string{}}
	for _, q := range previous {
		set.add(q)
	}
	return set
}

func (set *questionSet) add(q Exercise) {
	example := completedExample(q)
	set.examples = append(set.examples, example)
	set.seen[wordNorm(example)] = true
	if strings.Contains(q.Sentence, "___") {
		set.seen[wordNorm(q.Sentence)] = true
	}
}

func (set *questionSet) duplicate(q Exercise) bool {
	return set.seen[wordNorm(completedExample(q))] ||
		strings.Contains(q.Sentence, "___") && set.seen[wordNorm(q.Sentence)]
}

func (set *questionSet) examplesToAvoid() []string {
	set.mu.Lock()
	defer set.mu.Unlock()
	return append([]string{}, set.examples...)
}

// Concurrent reviewers can compare against earlier drafts in the same window.
// Keep them out of the approved examples sent to the writer. Never hold the
// lock during ranking or a model call.
func (set *questionSet) beginReview(q *Exercise) ([]string, bool) {
	set.mu.Lock()
	if set.duplicate(*q) {
		set.mu.Unlock()
		return nil, false
	}
	sentence := completedExample(*q)
	key := wordNorm(sentence)
	examples := append([]string{}, set.examples...)
	for _, other := range set.pending {
		if wordNorm(other) != key {
			examples = append(examples, other)
		}
	}
	set.pending[q] = sentence
	set.mu.Unlock()
	return comparisonExamples(sentence, examples), true
}

// Two identical drafts can finish review together. Only the first successful
// commit wins. Failed reviews and cancellations leave no reservations.
func (set *questionSet) finishReview(q *Exercise, approved bool) bool {
	set.mu.Lock()
	defer set.mu.Unlock()
	delete(set.pending, q)
	if !approved || set.duplicate(*q) {
		return false
	}
	set.add(*q)
	return true
}
