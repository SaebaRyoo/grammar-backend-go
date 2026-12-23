package grammar

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func expiredError() error {
	return &APIError{Status: 410, Message: "This training has expired. Generate a new session; your scores have been preserved.", Code: "TRAINING_EXPIRED"}
}
func sessionIsExpired(s *Session) bool { return s.PurgedAt != nil || !s.ExpiresAt.After(time.Now()) }
func jsonValue(v any) string {
	b, _ := json.Marshal(v)
	if string(b) == "null" {
		return "[]"
	}
	return string(b)
}

func (s *Store) SaveSession(ctx context.Context, session *Session) error {
	session.Scenes = SceneList(session.Scene, session.Scenes)
	if len(session.Scenes) > 0 {
		session.Scene = session.Scenes[0]
	}
	if session.CreatedAt.IsZero() {
		session.CreatedAt = time.Now().UTC()
	}
	if session.ExpiresAt.IsZero() {
		days := s.RetentionDays
		if days == 0 {
			days = 7
		}
		session.ExpiresAt = session.CreatedAt.Add(time.Duration(days) * 24 * time.Hour)
	}
	if session.QuestionCount == 0 {
		session.QuestionCount = len(session.Questions)
	}
	if session.QuestionCount < len(session.Questions) {
		return &APIError{Status: 400, Message: "The target question count cannot be smaller than the generated set."}
	}
	if session.GenerationStatus == "" {
		if len(session.Questions) >= session.QuestionCount {
			session.GenerationStatus = "complete"
		} else {
			session.GenerationStatus = "pending"
		}
	}
	return s.ORM.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var userID *string
		if session.Provider != "bank" {
			var owner string
			err := gormRaw(tx, "SELECT owner_key,user_id FROM billing_runs WHERE session_id=$1 AND status='active' FOR UPDATE", session.ID).Row().Scan(&owner, &userID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				session.Owner = owner
			}
		}
		row := map[string]any{"id": session.ID, "owner_key": session.Owner, "rule_ids": gorm.Expr("ARRAY(SELECT jsonb_array_elements_text(?::jsonb)::integer)", jsonValue(session.RuleIDs)), "section_ids": gorm.Expr("ARRAY(SELECT jsonb_array_elements_text(?::jsonb))", jsonValue(session.SectionIDs)), "scene": session.Scene, "scenes": gorm.Expr("ARRAY(SELECT jsonb_array_elements_text(?::jsonb))", jsonValue(session.Scenes)), "custom_scene": session.CustomScene, "provider": session.Provider, "created_at": session.CreatedAt, "expires_at": session.ExpiresAt, "question_count": session.QuestionCount, "generation_status": session.GenerationStatus, "generation_error": session.GenerationError}
		if userID != nil {
			row["user_id"] = *userID
		}
		if session.GenerationPlan != nil {
			encoded, err := json.Marshal(session.GenerationPlan)
			if err != nil {
				return err
			}
			row["generation_plan"] = gorm.Expr("?::jsonb", string(encoded))
		}
		if err := tx.Table("training_sessions").Create(row).Error; err != nil {
			return err
		}
		for position, q := range session.Questions {
			row := map[string]any{"id": q.ID, "session_id": session.ID, "position": position, "rule_id": q.RuleID, "section_id": q.SectionID, "sentence": q.Sentence, "options": gorm.Expr("?::jsonb", jsonValue(q.Options)), "answer": q.Answer, "explanation": q.Explanation}
			if q.Structure != nil {
				row["structure"] = gorm.Expr("?::jsonb", jsonValue(q.Structure))
			}
			if err := tx.Table("training_questions").Create(row).Error; err != nil {
				return err
			}
		}
		return settleBillingBatch(ctx, ormConnection{db: tx}, session.ID, 0, len(session.Questions))
	})
}

// The existing queries use PostgreSQL's positional parameters, including repeated
// references. Rebind each occurrence for GORM, retaining its transaction/context
// handling while keeping the complex PostgreSQL locks and aggregates explicit.
var dollarParameter = regexp.MustCompile(`\$([1-9][0-9]*)`)

func gormSQL(query string, args []any) (string, []any) {
	// A versioned migration can contain PostgreSQL function-body $1 references.
	// With no bound arguments it must pass through untouched.
	if len(args) == 0 {
		return query, nil
	}
	values := []any{}
	sql := dollarParameter.ReplaceAllStringFunc(query, func(token string) string {
		index, _ := strconv.Atoi(token[1:])
		if index > len(args) {
			panic("missing internal SQL parameter")
		}
		values = append(values, args[index-1])
		return "?"
	})
	return sql, values
}
func gormRaw(db *gorm.DB, query string, args ...any) *gorm.DB {
	query, values := gormSQL(query, args)
	return db.Raw(query, values...)
}
func gormExec(db *gorm.DB, query string, args ...any) *gorm.DB {
	query, values := gormSQL(query, args)
	return db.Exec(query, values...)
}

type ormConnection struct{ db *gorm.DB }
type ormExecResult struct{ rows int64 }

func (r ormExecResult) RowsAffected() (int64, error) { return r.rows, nil }
func (c ormConnection) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return gormRaw(c.db.WithContext(ctx), query, args...).Row()
}
func (c ormConnection) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return gormRaw(c.db.WithContext(ctx), query, args...).Rows()
}
func (c ormConnection) ExecContext(ctx context.Context, query string, args ...any) (ormExecResult, error) {
	result := gormExec(c.db.WithContext(ctx), query, args...)
	return ormExecResult{rows: result.RowsAffected}, result.Error
}
func (c ormConnection) Commit() error   { return c.db.Commit().Error }
func (c ormConnection) Rollback() error { return c.db.Rollback().Error }
func (s *Store) beginORM(ctx context.Context) (ormConnection, error) {
	tx := s.ORM.WithContext(ctx).Begin()
	return ormConnection{db: tx}, tx.Error
}
func (s *Store) orm() ormConnection { return ormConnection{db: s.ORM} }

type rowScanner interface{ Scan(...any) error }

const sessionColumns = `id,owner_key,to_json(rule_ids),to_json(section_ids),scene,to_json(scenes),custom_scene,provider,created_at,completed_at,expires_at,purged_at,question_count,generation_plan,generation_status,generation_error`

func scanSession(row rowScanner) (*Session, error) {
	v := &Session{Questions: []Exercise{}, Attempts: []Attempt{}}
	var rules, sections, sceneIDs, plan []byte
	var completed, purged sql.NullTime
	err := row.Scan(&v.ID, &v.Owner, &rules, &sections, &v.Scene, &sceneIDs, &v.CustomScene, &v.Provider, &v.CreatedAt, &completed, &v.ExpiresAt, &purged, &v.QuestionCount, &plan, &v.GenerationStatus, &v.GenerationError)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(rules, &v.RuleIDs); err != nil {
		return nil, err
	}
	if err = json.Unmarshal(sections, &v.SectionIDs); err != nil {
		return nil, err
	}
	if err = json.Unmarshal(sceneIDs, &v.Scenes); err != nil {
		return nil, err
	}
	v.Scenes = SceneList(v.Scene, v.Scenes)
	if len(plan) > 0 && string(plan) != "null" {
		v.GenerationPlan = &GenerationPlan{}
		if err = json.Unmarshal(plan, v.GenerationPlan); err != nil {
			return nil, err
		}
	}
	if completed.Valid {
		v.CompletedAt = &completed.Time
	}
	if purged.Valid {
		v.PurgedAt = &purged.Time
	}
	return v, nil
}
func scanQuestion(row rowScanner) (Exercise, error) {
	var q Exercise
	var options, structure []byte
	err := row.Scan(&q.ID, &q.RuleID, &q.SectionID, &q.Sentence, &options, &q.Answer, &q.Explanation, &structure)
	if err == nil {
		err = json.Unmarshal(options, &q.Options)
	}
	if err == nil && len(structure) > 0 && string(structure) != "null" {
		err = json.Unmarshal(structure, &q.Structure)
	}
	return q, err
}

// A graded blank can complete a phrase that was not visible before submission.
// The original submission, retries and restored sessions use the same text.
const attemptColumns = `a.question_id,a.rule_id,a.choice,a.correct,q.answer,q.explanation,a.answered_at,q.sentence,q.options->>q.answer`

func scanAttempt(row rowScanner) (Attempt, error) {
	var a Attempt
	var sentence, answer string
	err := row.Scan(&a.QuestionID, &a.RuleID, &a.Choice, &a.Correct, &a.Answer, &a.Explanation, &a.AnsweredAt, &sentence, &answer)
	if err == nil && strings.Contains(sentence, "___") {
		a.completed = strings.Replace(sentence, "___", answer, 1)
	}
	return a, err
}

func (s *Store) GetSession(ctx context.Context, id, owner string) (*Session, error) {
	tx, err := s.beginORM(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	session, err := scanSession(tx.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM training_sessions WHERE id=$1 AND owner_key=$2 FOR SHARE`, id, owner))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if sessionIsExpired(session) {
		return nil, expiredError()
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,rule_id,section_id,sentence,options,answer,explanation,structure FROM training_questions WHERE session_id=$1 ORDER BY position`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		q, e := scanQuestion(rows)
		if e != nil {
			rows.Close()
			return nil, e
		}
		session.Questions = append(session.Questions, q)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT `+attemptColumns+` FROM training_attempts a JOIN training_questions q ON q.id=a.question_id AND q.session_id=a.session_id WHERE a.session_id=$1 ORDER BY a.answered_at`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		a, e := scanAttempt(rows)
		if e != nil {
			rows.Close()
			return nil, e
		}
		session.Attempts = append(session.Attempts, a)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	session.Billing, err = trainingBilling(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return session, nil
}

func (s *Store) SubmitAnswer(ctx context.Context, id, owner, questionID string, choice int) (Attempt, error) {
	var empty Attempt
	if choice < 0 || choice > 3 {
		return empty, &APIError{Status: 400, Message: "Select a valid answer."}
	}
	tx, err := s.beginORM(ctx)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback()
	session, err := scanSession(tx.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM training_sessions WHERE id=$1 AND owner_key=$2 FOR UPDATE`, id, owner))
	if errors.Is(err, sql.ErrNoRows) {
		return empty, &APIError{Status: 404, Message: "Session not found."}
	}
	if err != nil {
		return empty, err
	}
	if sessionIsExpired(session) {
		return empty, expiredError()
	}
	a, err := scanAttempt(tx.QueryRowContext(ctx, `SELECT `+attemptColumns+` FROM training_attempts a JOIN training_questions q ON q.id=a.question_id AND q.session_id=a.session_id WHERE a.session_id=$1 AND a.question_id=$2`, id, questionID))
	if err == nil {
		if e := tx.Commit(); e != nil {
			return empty, e
		}
		return a, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	q, err := scanQuestion(tx.QueryRowContext(ctx, `SELECT q.id,q.rule_id,q.section_id,q.sentence,q.options,q.answer,q.explanation,q.structure FROM training_questions q LEFT JOIN training_attempts a ON a.session_id=q.session_id AND a.question_id=q.id WHERE q.session_id=$1 AND a.question_id IS NULL ORDER BY q.position LIMIT 1`, id))
	if errors.Is(err, sql.ErrNoRows) || err == nil && q.ID != questionID {
		return empty, &APIError{Status: 409, Message: "Answer the current question first."}
	}
	if err != nil {
		return empty, err
	}
	a = Attempt{QuestionID: questionID, RuleID: q.RuleID, Choice: choice, Correct: choice == q.Answer, Answer: q.Answer, Explanation: q.Explanation}
	if strings.Contains(q.Sentence, "___") {
		a.completed = completedExample(q)
	}
	fact := storedAttempt{SessionID: id, QuestionID: questionID, RuleID: q.RuleID, Choice: choice, Correct: a.Correct}
	if err = tx.db.Clauses(clause.Returning{Columns: []clause.Column{{Name: "answered_at"}}}).Create(&fact).Error; err != nil {
		return empty, err
	}
	a.AnsweredAt = fact.AnsweredAt
	_, err = tx.ExecContext(ctx, `UPDATE training_sessions SET completed_at=COALESCE(completed_at,now()) WHERE id=$1 AND (SELECT COUNT(*) FROM training_questions WHERE session_id=$1)>=question_count AND (SELECT COUNT(*) FROM training_attempts WHERE session_id=$1)>=question_count`, id)
	if err != nil {
		return empty, err
	}
	if err = tx.Commit(); err != nil {
		return empty, err
	}
	return a, nil
}

func (s *Store) ListSessions(ctx context.Context, owner string) ([]TrainingSummary, error) {
	rows, err := s.orm().QueryContext(ctx, `SELECT s.id,to_json(s.rule_ids),to_json(s.section_ids),s.scene,to_json(s.scenes),s.custom_scene,s.provider,s.created_at,s.completed_at,s.expires_at,s.purged_at,s.question_count,a.answered_count,a.correct_count FROM training_sessions s LEFT JOIN LATERAL (SELECT COUNT(*)::int AS answered_count,COUNT(*) FILTER (WHERE correct)::int AS correct_count FROM training_attempts WHERE session_id=s.id) a ON true WHERE s.owner_key=$1 ORDER BY s.created_at DESC LIMIT 100`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []TrainingSummary{}
	for rows.Next() {
		var v TrainingSummary
		var rules, sections, sceneIDs []byte
		var completed, purged sql.NullTime
		err = rows.Scan(&v.ID, &rules, &sections, &v.Scene, &sceneIDs, &v.CustomScene, &v.Provider, &v.CreatedAt, &completed, &v.ExpiresAt, &purged, &v.QuestionCount, &v.AnsweredCount, &v.CorrectCount)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(rules, &v.RuleIDs); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(sections, &v.SectionIDs); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(sceneIDs, &v.Scenes); err != nil {
			return nil, err
		}
		v.Scenes = SceneList(v.Scene, v.Scenes)
		if completed.Valid {
			v.CompletedAt = &completed.Time
		}
		v.Expired = purged.Valid || !v.ExpiresAt.After(time.Now())
		result = append(result, v)
	}
	return result, rows.Err()
}

func (s *Store) Accuracy(ctx context.Context, owner, tz string) ([]RuleAccuracy, error) {
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, &APIError{Status: 400, Message: "Invalid time zone."}
	}
	rows, err := s.orm().QueryContext(ctx, `SELECT a.rule_id,COUNT(*)::int,COUNT(*) FILTER(WHERE a.correct)::int,COUNT(*) FILTER(WHERE (a.answered_at AT TIME ZONE $2)::date=(now() AT TIME ZONE $2)::date)::int,COUNT(*) FILTER(WHERE a.correct AND (a.answered_at AT TIME ZONE $2)::date=(now() AT TIME ZONE $2)::date)::int FROM training_attempts a JOIN training_sessions s ON s.id=a.session_id WHERE s.owner_key=$1 GROUP BY a.rule_id ORDER BY a.rule_id`, owner, tz)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []RuleAccuracy{}
	for rows.Next() {
		var v RuleAccuracy
		if err = rows.Scan(&v.RuleID, &v.History.Total, &v.History.Correct, &v.Today.Total, &v.Today.Correct); err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}

func (s *Store) Cleanup(ctx context.Context, batchSize, maxBatches int, dryRun bool) (CleanupResult, error) {
	result := CleanupResult{DryRun: dryRun}
	if batchSize < 1 || batchSize > 100 || maxBatches < 1 || maxBatches > 10000 {
		return result, fmt.Errorf("invalid cleanup batch limits")
	}
	var ready bool
	err := s.orm().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_attribute WHERE attrelid='training_attempts'::regclass AND attname='rule_id' AND attnotnull AND NOT attisdropped) AND NOT EXISTS(SELECT 1 FROM pg_constraint WHERE conrelid='training_attempts'::regclass AND confrelid='training_questions'::regclass AND contype='f')`).Scan(&ready)
	if err != nil {
		return result, err
	}
	if !ready {
		return result, fmt.Errorf("run database migrations before cleaning up training questions")
	}
	cutoff := time.Now().UTC()
	if !dryRun {
		if _, err = s.DB.ExecContext(ctx, "DELETE FROM ai_jobs WHERE finished_at < $1", cutoff.Add(-24*time.Hour)); err != nil {
			return result, err
		}
	}
	result.Vocabulary, err = s.cleanupVocabulary(ctx, cutoff, batchSize, maxBatches, dryRun)
	if err != nil {
		return result, err
	}
	result.Expressions, err = s.cleanupExpressions(ctx, cutoff, batchSize, maxBatches, dryRun)
	if err != nil {
		return result, err
	}
	if dryRun {
		err = s.orm().QueryRowContext(ctx, `SELECT COUNT(*)::int,COALESCE(SUM((SELECT COUNT(*) FROM training_questions q WHERE q.session_id=s.id)),0)::int FROM training_sessions s WHERE s.expires_at<=$1 AND s.purged_at IS NULL`, cutoff).Scan(&result.Sessions, &result.Questions)
		return result, err
	}
	for result.Batches < maxBatches {
		sessions, questions, err := s.cleanupBatch(ctx, cutoff, batchSize)
		if err != nil {
			return result, err
		}
		if sessions == 0 {
			break
		}
		result.Sessions += sessions
		result.Questions += questions
		result.Batches++
	}
	return result, nil
}
func (s *Store) cleanupBatch(ctx context.Context, cutoff time.Time, batchSize int) (int, int, error) {
	tx, err := s.beginORM(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM training_sessions WHERE expires_at<=$1 AND purged_at IS NULL ORDER BY expires_at,id LIMIT $2 FOR UPDATE SKIP LOCKED`, cutoff, batchSize)
	if err != nil {
		return 0, 0, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return 0, 0, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, 0, err
	}
	if len(ids) == 0 {
		return 0, 0, nil
	}
	deleted, err := tx.ExecContext(ctx, `DELETE FROM training_questions WHERE session_id IN(SELECT jsonb_array_elements_text($1::jsonb)::uuid)`, jsonValue(ids))
	if err != nil {
		return 0, 0, err
	}
	count, err := deleted.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE training_sessions SET purged_at=now(),generation_plan=NULL,generation_error='',generation_status='complete' WHERE id IN(SELECT jsonb_array_elements_text($1::jsonb)::uuid)`, jsonValue(ids))
	if err != nil {
		return 0, 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, 0, err
	}
	return len(ids), int(count), nil
}

type storedAttempt struct {
	SessionID  string    `gorm:"column:session_id;primaryKey"`
	QuestionID string    `gorm:"column:question_id;primaryKey"`
	RuleID     int       `gorm:"column:rule_id"`
	Choice     int       `gorm:"column:choice"`
	Correct    bool      `gorm:"column:correct"`
	AnsweredAt time.Time `gorm:"column:answered_at;default:now()"`
}

func (storedAttempt) TableName() string { return "training_attempts" }
