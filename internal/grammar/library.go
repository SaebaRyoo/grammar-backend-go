package grammar

import (
	"context"
	"encoding/json"
	"slices"
)

// The authenticated owner comes from the server, never the training payload.
// Offline generation, explicit template sessions and private topics stay separate.
type libraryReader struct {
	store *Store
	owner string
}

func (s *Server) generateBatch(ctx context.Context, input TrainingInput, owner string, previous []Exercise, remaining []int) (generatedBatch, error) {
	var library *libraryReader
	if owner != "" && input.Provider != "bank" && s.Generator.Vocabulary != nil &&
		input.CustomScene == "" && !slices.Contains(selectedScenarios(input), "custom") {
		library = &libraryReader{store: s.Store, owner: owner}
	}
	return s.Generator.generateFromPlan(ctx, input, previous, remaining, 5, library)
}

type libraryTopic struct {
	Rule    int    `json:"rule_id"`
	Section string `json:"section_id"`
	Level   string `json:"level"`
	Scene   string `json:"scene"`
}

func (job questionJob) topic() libraryTopic {
	return libraryTopic{job.lesson.RuleID, job.lesson.Sections[0].SectionID, job.lesson.Level, vocabularySceneID(job.scene.Scene)}
}

// Plain exercises stay in the learner's training, never in the shared
// catalog. Keep excluding them from new sessions while the source exists.
// Run the same check under the per-owner commit lock for concurrent sessions.
func privateExamples(ctx context.Context, db rowReader, owner string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT q.sentence, q.options->>q.answer
		FROM training_sessions s JOIN training_questions q ON q.session_id=s.id
		WHERE s.owner_key=$1 AND q.structure IS NULL AND s.provider IN ('openai','deepseek')
		AND s.custom_scene='' AND s.scene<>'custom' AND NOT ('custom'=ANY(s.scenes))
		AND q.options->>q.answer IS NOT NULL`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var sentence, answer string
		if err := rows.Scan(&sentence, &answer); err != nil {
			return nil, err
		}
		seen[exampleKey(Exercise{Sentence: sentence, Options: []string{answer}})] = true
	}
	return seen, rows.Err()
}

func (lib *libraryReader) seen(ctx context.Context) (map[string]bool, error) {
	seen, err := privateExamples(ctx, lib.store.DB, lib.owner)
	if err != nil {
		return nil, err
	}
	rows, err := lib.store.DB.QueryContext(ctx, `SELECT DISTINCT l.example_key
		FROM training_sessions s JOIN question_library_uses u ON u.session_id=s.id
		JOIN question_library l ON l.id=u.library_id WHERE s.owner_key=$1`, lib.owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		seen[key] = true
	}
	return seen, rows.Err()
}

// Read bounded candidate pools once per window. Apply the learner's exclusion
// before sampling so an extensive practice history cannot hide unseen entries.
func (lib *libraryReader) candidates(ctx context.Context, provider string, topics []libraryTopic) (map[libraryTopic][]Exercise, error) {
	rows, err := lib.store.DB.QueryContext(ctx, `WITH seen AS MATERIALIZED (
		SELECT l.example_key FROM training_sessions s JOIN question_library_uses u ON u.session_id=s.id
		JOIN question_library l ON l.id=u.library_id WHERE s.owner_key=$1
	)
	SELECT b.id,b.rule_id,b.section_id,b.level,b.scene,b.sentence,b.options,b.answer,b.explanation,b.structure
	FROM jsonb_to_recordset($2::jsonb) AS t(rule_id integer,section_id text,level text,scene text)
	CROSS JOIN LATERAL (
		SELECT l.* FROM question_library l
		WHERE l.status='ready' AND l.provider=$3 AND l.rule_id=t.rule_id AND l.section_id=t.section_id
		AND l.level=t.level AND l.scene=t.scene AND l.example_key NOT IN (SELECT example_key FROM seen)
		ORDER BY random() LIMIT 64
	) b`, lib.owner, jsonValue(topics), provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pools := map[libraryTopic][]Exercise{}
	for rows.Next() {
		var q Exercise
		var opts, parts []byte
		var topic libraryTopic
		if err := rows.Scan(&q.ID, &topic.Rule, &topic.Section, &topic.Level, &topic.Scene, &q.Sentence, &opts, &q.Answer, &q.Explanation, &parts); err != nil {
			return nil, err
		}
		q.RuleID, q.SectionID = topic.Rule, topic.Section
		if json.Unmarshal(opts, &q.Options) != nil || json.Unmarshal(parts, &q.Structure) != nil ||
			libraryKey(q) != q.ID || prepareQuestionStructure(&q) != nil {
			continue
		}
		pools[topic] = append(pools[topic], q)
	}
	return pools, rows.Err()
}

// Before initial delivery, a compatible exercise may seed its own three-word
// assignment from a single unit in the correct volume. Refills must always
// respect the exact stored choices, even if the pool changed in the meantime.
func (catalog vocabularyCatalog) unitForExample(topic libraryTopic, q Exercise) (VocabularyUnit, bool) {
	example := completedExample(q)
	for _, unit := range catalog[topic.Scene][vocabularyBook(topic.Level)] {
		if !usesVocabulary(example, unit.Words) {
			continue
		}
		preferred := map[string]bool{}
		for _, w := range unit.Words {
			if usesVocabulary(example, []string{w}) {
				preferred[w] = true
			}
		}
		unit.Words = newVocabularySampler(catalog).sampleWords(slices.Clone(unit.Words), topic.Level, preferred, 3)
		return unit, true
	}
	return VocabularyUnit{}, false
}

func (lib *libraryReader) match(ctx context.Context, provider string, catalog vocabularyCatalog, jobs []questionJob, positions []int, plan []VocabularyUnit, initial bool, state *questionSet) (map[int]Exercise, error) {
	seen, err := lib.seen(ctx)
	if err != nil {
		return nil, err
	}
	state.seen = seen
	var topics []libraryTopic
	for _, i := range positions {
		if topic := jobs[i].topic(); !slices.Contains(topics, topic) {
			topics = append(topics, topic)
		}
	}
	pools, err := lib.candidates(ctx, provider, topics)
	if err != nil {
		return nil, err
	}
	// Reserve diverse examples across these slots without adding future
	// exercise text to the current generation prompt.
	selected := newQuestionSet(nil)
	hits := map[int]Exercise{}
	for _, i := range positions {
		job := jobs[i]
		topic := job.topic()
		pool := pools[topic]
		// Prefer the original sample, then consider other units only while
		// first planning a new session. Reserve no unseen rows for future use.
		for _, adapt := range []bool{false, true} {
			if adapt && (!initial || i >= len(plan)) {
				break
			}
			for j, q := range pool {
				candidate := job
				var unit VocabularyUnit
				if adapt {
					var ok bool
					unit, ok = catalog.unitForExample(topic, q)
					if !ok {
						continue
					}
					candidate.scene.Vocabulary = unit.Words
				}
				if _, err := candidate.validate(asDraft(q, i)); err != nil || !state.distinct(q, false) || !selected.distinct(q, true) {
					continue
				}
				if adapt {
					plan[i] = unit
					jobs[i] = candidate
				}
				q.origin = &questionOrigin{scene: topic.Scene, level: topic.Level, reusedID: q.ID}
				hits[i] = q
				pools[topic] = slices.Delete(pool, j, j+1)
				break
			}
			if _, found := hits[i]; found {
				break
			}
		}
	}
	return hits, nil
}
