package grammar

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"

	"gorm.io/gorm"
)

// WithGenerationLock serializes model calls across API processes, without holding
// the session row lock used to grade answers. PostgreSQL releases the advisory
// lock on connection failure, so an interrupted request can be retried safely.
func (s *Store) WithGenerationLock(ctx context.Context, id, owner string, work func(context.Context, *Session) error) (bool, error) {
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	key := "generation:" + id
	var locked bool
	if err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, key).Scan(&locked); err != nil {
		return false, err
	}
	if !locked {
		return false, nil
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, unlockErr := conn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock(hashtext($1))`, key); unlockErr != nil {
			// Never return a possibly locked connection to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	session, err := s.GetSession(ctx, id, owner)
	if err != nil {
		return true, err
	}
	if session == nil {
		return true, &APIError{Status: 404, Message: "Session not found."}
	}
	return true, work(ctx, session)
}

func (s *Store) SetGenerationState(ctx context.Context, id, owner, status, message string) error {
	switch status {
	case "pending", "generating", "failed", "complete":
	default:
		return &APIError{Status: 400, Message: "Invalid generation state."}
	}
	result := s.ORM.WithContext(ctx).Table("training_sessions").Where("id=? AND owner_key=? AND expires_at>now() AND purged_at IS NULL", id, owner).Updates(map[string]any{"generation_status": status, "generation_error": message})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		return nil
	}
	session, err := s.GetSession(ctx, id, owner)
	if err != nil {
		return err
	}
	if session == nil {
		return &APIError{Status: 404, Message: "Session not found."}
	}
	return expiredError()
}

// AppendGenerated commits a validated batch exactly once, checking its starting
// offset under the same session row lock used by grading and expiry cleanup.
func (s *Store) AppendGenerated(ctx context.Context, id, owner string, expectedCount int, questions []Exercise) error {
	if expectedCount < 0 || len(questions) == 0 {
		return &APIError{Status: 409, Message: "There is no question batch to append."}
	}
	return s.ORM.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		tx := ormConnection{db: db}
		session, err := scanSession(tx.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM training_sessions WHERE id=$1 AND owner_key=$2 FOR UPDATE`, id, owner))
		if errors.Is(err, sql.ErrNoRows) {
			return &APIError{Status: 404, Message: "Session not found."}
		}
		if err != nil {
			return err
		}
		if sessionIsExpired(session) {
			return expiredError()
		}
		var count int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM training_questions WHERE session_id=$1`, id).Scan(&count); err != nil {
			return err
		}
		if count != expectedCount {
			return &APIError{Status: 409, Message: "This question batch was already appended. Refresh the training."}
		}
		if count+len(questions) > session.QuestionCount {
			return &APIError{Status: 409, Message: "This batch exceeds the requested question count."}
		}
		for offset, q := range questions {
			row := map[string]any{"id": q.ID, "session_id": id, "position": count + offset, "rule_id": q.RuleID, "section_id": q.SectionID, "sentence": q.Sentence, "options": gorm.Expr("?::jsonb", jsonValue(q.Options)), "answer": q.Answer, "explanation": q.Explanation}
			if q.Structure != nil {
				row["structure"] = gorm.Expr("?::jsonb", jsonValue(q.Structure))
			}
			if err = db.Table("training_questions").Create(row).Error; err != nil {
				return err
			}
		}
		if err = settleBillingBatch(ctx, tx, id, count, len(questions)); err != nil {
			return err
		}
		status := "pending"
		if count+len(questions) == session.QuestionCount {
			status = "complete"
		}
		if err = db.Table("training_sessions").Where("id=?", id).Updates(map[string]any{"generation_status": status, "generation_error": ""}).Error; err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE training_sessions SET completed_at=COALESCE(completed_at,now()) WHERE id=$1 AND (SELECT COUNT(*) FROM training_questions WHERE session_id=$1)>=question_count AND (SELECT COUNT(*) FROM training_attempts WHERE session_id=$1)>=question_count`, id)
		return err
	})
}
