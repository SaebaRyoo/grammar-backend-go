package grammar

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"gorm.io/gorm"
)

// Transient metadata, never part of the learner's payload or model input.
type questionOrigin struct {
	scene, level string
	reusedID     string
}

func normalizedQuestion(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func libraryHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// IDs and option positions vary per attempt. The answer is identified by
// its wording so shuffling cannot change the identity of an exercise.
func libraryKey(q Exercise) string {
	options := make([]string, len(q.Options))
	for i, o := range q.Options {
		options[i] = normalizedQuestion(o)
	}
	answer := ""
	if q.Answer >= 0 && q.Answer < len(options) {
		answer = options[q.Answer]
	}
	slices.Sort(options)
	return libraryHash(jsonValue([]any{normalizedQuestion(q.Sentence), options, answer}))
}

func exampleKey(q Exercise) string { return libraryHash(normalizedQuestion(completedExample(q))) }

func libraryStatus(q Exercise, reviewed bool) string {
	job := questionJob{lesson: generationRule{RuleID: q.RuleID, Sections: []generationSection{{SectionID: q.SectionID}}}}
	if _, err := job.validate(asDraft(q, 0)); err != nil || q.origin.level == "" ||
		!strings.ContainsFunc(q.Explanation, func(r rune) bool { return unicode.Is(unicode.Han, r) }) ||
		!strings.ContainsFunc(q.Explanation, func(r rune) bool { return unicode.Is(unicode.Latin, r) }) {
		return "invalid"
	}
	if !reviewed {
		return "review"
	}
	if sceneLabel(q.origin.scene) == "" {
		return "scene"
	}
	if prepareQuestionStructure(&q) != nil {
		return "structure"
	}
	return "ready"
}

func asDraft(q Exercise, index int) wireQuestion {
	return wireQuestion{QuestionIndex: &index, RuleID: q.RuleID, SectionID: q.SectionID, Sentence: q.Sentence, Options: q.Options, Answer: &q.Answer, Explanation: q.Explanation, Structure: q.Structure}
}

func libraryAllowed(session *Session) bool {
	return (session.Provider == "deepseek" || session.Provider == "openai") && session.CustomScene == "" &&
		session.Scene != "custom" && !slices.Contains(session.Scenes, "custom")
}

// Save the reusable copy and its first delivery in the same transaction as
// grading data and settlement. An existing disabled item stays disabled.
func archiveQuestion(ctx context.Context, tx ormConnection, session *Session, q Exercise, source string, reviewed bool) error {
	if !libraryAllowed(session) || q.Structure == nil {
		return nil
	}
	key := libraryKey(q)
	if q.origin.reusedID != "" {
		if q.origin.reusedID != key {
			return fmt.Errorf("library question identity changed")
		}
		source = "reused"
	} else {
		status := libraryStatus(q, reviewed)
		_, err := tx.ExecContext(ctx, `INSERT INTO question_library
			(id,example_key,provider,rule_id,section_id,level,scene,sentence,options,answer,explanation,structure,status)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10,$11,$12::jsonb,$13)
			ON CONFLICT(id) DO UPDATE SET provider=excluded.provider,rule_id=excluded.rule_id,
			section_id=excluded.section_id,level=excluded.level,scene=excluded.scene,
			sentence=excluded.sentence,options=excluded.options,answer=excluded.answer,
			explanation=excluded.explanation,structure=excluded.structure,status=excluded.status
			WHERE question_library.status NOT IN ('ready','disabled') AND excluded.status='ready'`,
			key, exampleKey(q), session.Provider, q.RuleID, q.SectionID, q.origin.level, q.origin.scene, q.Sentence, jsonValue(q.Options), q.Answer, q.Explanation, jsonValue(q.Structure), status)
		if err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO question_library_uses(question_id,session_id,library_id,source) VALUES($1,$2,$3,$4)`, q.ID, session.ID, key, source)
	return err
}

func saveTrainingQuestions(ctx context.Context, db *gorm.DB, session *Session, start int, questions []Exercise) error {
	tx := ormConnection{db: db}
	var keys []string
	for _, q := range questions {
		if q.origin != nil {
			keys = append(keys, exampleKey(q))
		}
	}
	if len(keys) > 0 {
		// Two concurrent trainings may have picked the same unseen item.
		// Serialize only the short commit phase, never the model calls.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('grammar.library'),hashtext($1))`, session.Owner); err != nil {
			return err
		}
		var repeated bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM training_sessions s JOIN question_library_uses u ON u.session_id=s.id
			JOIN question_library l ON l.id=u.library_id
			WHERE s.owner_key=$1 AND l.example_key IN (SELECT jsonb_array_elements_text($2::jsonb)))`,
			session.Owner, jsonValue(keys)).Scan(&repeated); err != nil {
			return err
		}
		if !repeated {
			private, err := privateExamples(ctx, tx, session.Owner)
			if err != nil {
				return err
			}
			repeated = slices.ContainsFunc(keys, func(key string) bool { return private[key] })
		}
		if repeated {
			return &APIError{Status: 409, Code: "AI_QUESTION_RETRY", Message: "Another training already received this example. Please retry."}
		}
	}
	for offset, q := range questions {
		row := map[string]any{"id": q.ID, "session_id": session.ID, "position": start + offset, "rule_id": q.RuleID, "section_id": q.SectionID, "sentence": q.Sentence, "options": gorm.Expr("?::jsonb", jsonValue(q.Options)), "answer": q.Answer, "explanation": q.Explanation}
		if q.Structure != nil {
			row["structure"] = gorm.Expr("?::jsonb", jsonValue(q.Structure))
		}
		if err := db.Table("training_questions").Create(row).Error; err != nil {
			return err
		}
		if q.origin != nil {
			if err := archiveQuestion(ctx, tx, session, q, "generated", true); err != nil {
				return err
			}
		}
	}
	return nil
}

// The original position of a partially delivered legacy question is not its
// display offset. A scene is usable only when the plan is unambiguous.
func historicalScene(s *Session, q Exercise) string {
	scenes := selectedScenarios(TrainingInput{Scene: s.Scene, Scenes: s.Scenes})
	if len(scenes) == 1 {
		return vocabularySceneID(scenes[0])
	}
	if s.GenerationPlan == nil || len(s.GenerationPlan.Allocation) == 0 {
		return ""
	}
	input := s.GenerationPlan.Input
	input.Allocation = s.GenerationPlan.Allocation
	order, err := planQuestionOrder(input)
	if err != nil || len(order) != s.QuestionCount {
		return ""
	}
	all, matched := map[string]bool{}, map[string]bool{}
	for j, rule := range order {
		if rule != q.RuleID {
			continue
		}
		scene := vocabularySceneID(scenes[j%len(scenes)])
		all[scene] = true
		if j < len(s.GenerationPlan.Vocabulary) {
			unit := s.GenerationPlan.Vocabulary[j]
			if unit.Scene == scene && usesVocabulary(completedExample(q), unit.Words) {
				matched[scene] = true
			}
		}
	}
	if len(matched) == 1 {
		all = matched
	}
	if len(all) == 1 {
		for scene := range all {
			return scene
		}
	}
	return ""
}

// SyncQuestionLibrary catches up with older API processes during a rolling
// deployment. Serialize with migrations and other launching API instances.
func (s *Store) SyncQuestionLibrary(ctx context.Context) (int, error) {
	tx, err := s.beginORM(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('grammar_schema_migrations'))`); err != nil {
		return 0, err
	}
	count, err := archiveHistoricalQuestions(ctx, tx, nil)
	if err != nil {
		return 0, err
	}
	return count, tx.Commit()
}

// A nonempty session list scopes the final check inside a cleanup transaction.
// Read in bounded pages. The session share lock keeps cleanup from deleting a
// source exercise between the read and the archive commit.
func archiveHistoricalQuestions(ctx context.Context, tx ormConnection, ids []string) (int, error) {
	var sessions any
	if len(ids) > 0 {
		sessions = jsonValue(ids)
	}
	count := 0
	var last any
	for {
		rows, err := tx.QueryContext(ctx, `SELECT q.id,q.session_id,q.rule_id,q.section_id,q.sentence,q.options,q.answer,q.explanation,q.structure,
			s.provider,s.scene,to_json(s.scenes),s.question_count,s.generation_plan,
			CASE WHEN gs.rule_id=q.rule_id THEN r.level ELSE '' END,
			EXISTS(SELECT 1 FROM billing_ledger b JOIN billing_usage u
				ON u.run_id=b.run_id AND u.start_position=b.start_position
				WHERE b.session_id=q.session_id AND b.kind='consume' AND q.position>=b.start_position
				AND q.position<b.start_position+b.question_count AND u.purpose='review' AND u.delivered AND u.outcome='accepted')
			FROM training_questions q JOIN training_sessions s ON s.id=q.session_id
			JOIN grammar_rules r ON r.id=q.rule_id JOIN grammar_sections gs ON gs.id=q.section_id
			WHERE q.structure IS NOT NULL AND s.provider IN ('openai','deepseek') AND s.custom_scene='' AND s.scene<>'custom'
			AND NOT ('custom'=ANY(s.scenes)) AND ($1::uuid IS NULL OR q.id>$1)
			AND ($2::jsonb IS NULL OR q.session_id IN (SELECT jsonb_array_elements_text($2::jsonb)::uuid))
            AND NOT EXISTS (SELECT 1 FROM question_library_uses u WHERE u.question_id=q.id)
			ORDER BY q.id LIMIT 200 FOR SHARE OF s`, last, sessions)
		if err != nil {
			return count, err
		}
		type record struct {
			s        Session
			q        Exercise
			reviewed bool
		}
		var page []record
		for rows.Next() {
			var r record
			q, s := &r.q, &r.s
			var plan, structure []byte
			var level string
			err = rows.Scan(&q.ID, &s.ID, &q.RuleID, &q.SectionID, &q.Sentence, newJSONScan(&q.Options), &q.Answer, &q.Explanation, &structure,
				&s.Provider, &s.Scene, newJSONScan(&s.Scenes), &s.QuestionCount, &plan, &level, &r.reviewed)
			if err != nil {
				rows.Close()
				return count, err
			}
			if len(plan) > 0 && json.Unmarshal(plan, &s.GenerationPlan) != nil {
				s.GenerationPlan = nil
			}
			if len(structure) > 0 && json.Unmarshal(structure, &q.Structure) != nil {
				q.Structure = nil
			}
			q.origin = &questionOrigin{level: level, scene: historicalScene(s, *q)}
			page = append(page, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return count, err
		}
		if len(page) == 0 {
			return count, nil
		}
		for _, r := range page {
			if err := archiveQuestion(ctx, tx, &r.s, r.q, "history", r.reviewed); err != nil {
				return count, err
			}
			last = r.q.ID
			count++
		}
	}
}
