package grammar

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Coverage is global to the shared library, not a learner's mastery record.
// Keep only catalog terms in memory. Local deliveries update the snapshot on
// commit; a periodic reload also picks up other API instances and backfills.
type vocabularyHistory struct {
	mu     sync.Mutex
	index  *vocabularyIndex
	loaded time.Time
}

func (s *Store) coveredVocabulary(ctx context.Context, catalog vocabularyCatalog) (*vocabularyIndex, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT l.sentence, l.options->>l.answer
		FROM question_library l
		WHERE l.answer >= 0 AND l.options->>l.answer IS NOT NULL
		AND EXISTS (SELECT 1 FROM question_library_uses u WHERE u.library_id=l.id)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	v := indexTargets(catalog)
	for rows.Next() {
		var sentence, correct string
		if err := rows.Scan(&sentence, &correct); err != nil {
			return nil, err
		}
		// Pass only the correct option through the same completion and term
		// matching as the coverage report. One match is enough for sampling.
		v.count(Exercise{Sentence: sentence, Options: []string{correct}}, 1, 0, false)
	}
	return v, rows.Err()
}

func (s *Server) prepareTrainingVocabulary(ctx context.Context, input *TrainingInput) error {
	g := s.Generator
	if input.Provider == "bank" || len(input.vocabulary) > 0 || g.Vocabulary == nil || input.CustomScene != "" || slices.Contains(selectedScenarios(*input), "custom") {
		return g.prepareVocabulary(input)
	}
	h := &s.history
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.index == nil || time.Since(h.loaded) >= 5*time.Minute {
		index, err := s.Store.coveredVocabulary(ctx, g.Vocabulary)
		if err != nil {
			return err
		}
		h.index, h.loaded = index, time.Now()
	}
	return g.planVocabulary(input, h.index)
}

func (h *vocabularyHistory) record(questions []Exercise) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.index == nil {
		return
	}
	for _, q := range questions {
		if q.origin != nil && q.Structure != nil {
			h.index.count(q, 1, 0, false)
		}
	}
}
