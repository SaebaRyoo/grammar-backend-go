package grammar

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"time"
)

const expressionColumns = `id,input,task,answer,feedback,review_count,created_at,expires_at`

func scanExpression(row interface{ Scan(...any) error }) (*ExpressionPractice, error) {
	var practice ExpressionPractice
	var input, task, feedback []byte
	err := row.Scan(&practice.ID, &input, &task, &practice.Answer, &feedback, &practice.ReviewCount, &practice.CreatedAt, &practice.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(input, &practice.Input); err != nil {
		return nil, err
	}
	if len(task) > 0 {
		if err = json.Unmarshal(task, &practice.Task); err != nil {
			return nil, err
		}
	}
	if len(feedback) > 0 {
		if err = json.Unmarshal(feedback, &practice.Feedback); err != nil {
			return nil, err
		}
	}
	if !practice.ExpiresAt.After(time.Now()) {
		return nil, &APIError{Status: 410, Code: "EXPRESSION_EXPIRED", Message: "This scene has expired. Start a new expression practice."}
	}
	return &practice, nil
}

func (s *Store) GetExpression(ctx context.Context, id, owner string) (*ExpressionPractice, error) {
	return scanExpression(s.orm().QueryRowContext(ctx, `SELECT `+expressionColumns+` FROM expression_practices WHERE id=$1 AND owner_key=$2`, id, owner))
}

// The connection-scoped lock serializes AI requests from the same learner across
// processes without holding a row lock or transaction during the model request.
func (s *Store) withExpressionLock(ctx context.Context, owner string, action func() error) error {
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var locked bool
	if err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, "expression:"+owner).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return &APIError{Status: 409, Code: "EXPRESSION_BUSY", Message: "Your scene or feedback is still being prepared. Please retry shortly."}
	}
	defer func() {
		release, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(release, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, "expression:"+owner); err != nil {
			// A failed unlock must never return a locked connection to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return action()
}

func (s *Store) reserveExpression(ctx context.Context, owner string, input ExpressionInput) (*ExpressionPractice, error) {
	practice, err := scanExpression(s.orm().QueryRowContext(ctx, `SELECT `+expressionColumns+` FROM expression_practices WHERE owner_key=$1 AND request_id=$2`, owner, input.RequestID))
	if err != nil {
		return nil, err
	}
	if practice != nil {
		if practice.Input != input {
			return nil, &APIError{Status: 409, Message: "This requestId belongs to a different scene request."}
		}
		return practice, nil
	}
	var count int
	if err = s.orm().QueryRowContext(ctx, `SELECT count(*) FROM expression_practices WHERE owner_key=$1 AND created_at>now()-interval '24 hours'`, owner).Scan(&count); err != nil {
		return nil, err
	}
	if count >= 20 {
		return nil, &APIError{Status: 429, Code: "EXPRESSION_LIMIT", Message: "You have reached today's 20-scene limit. Continue an existing scene or try again tomorrow."}
	}
	days := s.RetentionDays
	if days < 1 {
		days = 7
	}
	practice = &ExpressionPractice{ID: NewID(), Input: input, CreatedAt: time.Now().UTC()}
	practice.ExpiresAt = practice.CreatedAt.Add(time.Duration(days) * 24 * time.Hour)
	_, err = s.orm().ExecContext(ctx, `INSERT INTO expression_practices(id,owner_key,request_id,input,created_at,expires_at) VALUES($1,$2,$3,$4::jsonb,$5,$6)`, practice.ID, owner, input.RequestID, jsonValue(input), practice.CreatedAt, practice.ExpiresAt)
	return practice, err
}

func (s *Store) saveExpressionTask(ctx context.Context, practice *ExpressionPractice) error {
	_, err := s.orm().ExecContext(ctx, `UPDATE expression_practices SET task=$2::jsonb WHERE id=$1 AND task IS NULL`, practice.ID, jsonValue(practice.Task))
	return err
}

func (s *Store) saveExpressionFeedback(ctx context.Context, practice *ExpressionPractice, answer string, feedback *ExpressionFeedback) error {
	result, err := s.orm().ExecContext(ctx, `UPDATE expression_practices SET answer=$2,feedback=$3::jsonb,review_count=review_count+1 WHERE id=$1 AND review_count=$4 AND expires_at>now()`, practice.ID, answer, jsonValue(feedback), practice.ReviewCount)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return &APIError{Status: 409, Message: "This scene changed while you were writing. Reload it before submitting again."}
	}
	practice.Answer, practice.Feedback = answer, feedback
	practice.ReviewCount++
	return nil
}

func (s *Store) cleanupExpressions(ctx context.Context, cutoff time.Time, batchSize, maxBatches int, dryRun bool) (int, error) {
	if dryRun {
		var count int
		err := s.orm().QueryRowContext(ctx, `SELECT count(*) FROM expression_practices WHERE expires_at<=$1`, cutoff).Scan(&count)
		return count, err
	}
	total := 0
	for range maxBatches {
		result, err := s.orm().ExecContext(ctx, `DELETE FROM expression_practices WHERE id IN (SELECT id FROM expression_practices WHERE expires_at<=$1 ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED)`, cutoff, batchSize)
		if err != nil {
			return total, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return total, err
		}
		total += int(count)
		if count < int64(batchSize) {
			break
		}
	}
	return total, nil
}
