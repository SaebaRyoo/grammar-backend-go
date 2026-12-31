package grammar

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

const (
	defaultAIQueueCapacity = 1000
	defaultAIConcurrency   = 20
)

// Only persist validated business inputs, never HTTP requests or credentials.
type aiInput struct {
	Textbook       *textbookInput   `json:"textbook,omitempty"`
	QuoteID        string           `json:"quoteId,omitempty"`
	Plan           *GenerationPlan  `json:"plan,omitempty"`
	SessionID      string           `json:"sessionId,omitempty"`
	GeneratedCount int              `json:"generatedCount,omitempty"`
	Resume         bool             `json:"resume,omitempty"`
	Scene          *ExpressionInput `json:"scene,omitempty"`
	PracticeID     string           `json:"practiceId,omitempty"`
	Answer         string           `json:"answer,omitempty"`
}

type aiJob struct {
	ID, Owner, Kind, Resource, Lease string
	Input                            aiInput
	// Set only once this worker begins generating a billable refill.
	refillRunID       string
	refillDeferred    []int
	awaitingStructure map[int]wireQuestion
	textbookResult    *textbookFeedback
}

func (job aiJob) fingerprint() string {
	if job.Kind == "training" {
		// Ignore server-selected vocabulary and allocation on a quote retry.
		return billingInputHash(job.Input.Plan.Input)
	}
	hash := sha256.Sum256([]byte(jsonValue(job.Input)))
	return hex.EncodeToString(hash[:])
}

func queueTransaction(ctx context.Context, db *sql.DB, lock string) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", lock); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func aiMissing() error { return &APIError{Status: 404, Message: "AI task not found."} }

// The admission lock protects the capacity check, active keys and cancellation.
// Neither the transaction nor a connection survives the enqueue operation.
func (s *Server) enqueueAI(ctx context.Context, job aiJob) (id string, duplicate bool, err error) {
	select {
	case s.queue.admit <- struct{}{}:
		defer func() { <-s.queue.admit }()
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
	tx, err := queueTransaction(ctx, s.Store.DB, "grammar.ai.admit")
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	fingerprint := job.fingerprint()
	var owner, hash, kind string
	err = tx.QueryRowContext(ctx, `SELECT id,owner_key,request_hash,kind FROM ai_jobs
 WHERE finished_at IS NULL AND (resource=$1 OR ($2 AND owner_key=$3 AND kind IN ('expression','feedback'))) LIMIT 1`,
		job.Resource, job.Kind == "expression" || job.Kind == "feedback", job.Owner).Scan(&id, &owner, &hash, &kind)
	if err == nil {
		if owner != job.Owner {
			return "", false, aiMissing()
		}
		if kind != job.Kind || hash != fingerprint {
			return "", false, &APIError{Status: 409, Code: "AI_JOB_CONFLICT", Message: "上一个请求仍在处理中，请稍后重试。 / A different request is still in progress."}
		}
		return id, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	var total int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM ai_jobs WHERE finished_at IS NULL").Scan(&total); err != nil {
		return "", false, err
	}
	if total >= s.Config.AIQueueCapacity {
		return "", false, &APIError{Status: 429, Code: "AI_QUEUE_FULL", Message: "当前排队人数较多，请稍后再试。 / The AI queue is full. Please try again shortly."}
	}
	switch job.Kind {
	case "training":
		q, e := startBillingRunTx(ctx, tx, job.Input.QuoteID, job.Owner, job.Input.Plan.Input, "", 0)
		if e != nil {
			return "", false, e
		}
		// Count unfinished creations too. Concurrent submissions cannot bypass
		// the hourly quota while the first requests are still waiting for AI.
		var recent int
		err = tx.QueryRowContext(ctx, `SELECT
    (SELECT count(*) FROM training_sessions WHERE owner_key=$1 AND created_at>now()-interval '1 hour') +
    (SELECT count(*) FROM ai_jobs j WHERE j.owner_key=$1 AND j.kind='training' AND j.finished_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM billing_runs r JOIN training_sessions t ON t.id=r.session_id
                      WHERE r.id=(j.payload->>'quoteId')::uuid))
    WHERE NOT EXISTS(SELECT 1 FROM training_sessions WHERE id=$2)`, job.Owner, q.SessionID).Scan(&recent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
		if recent >= 30 {
			return "", false, trainingLimit()
		}
	case "textbook":
		var recent int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM ai_jobs WHERE owner_key=$1 AND kind='textbook' AND created_at>now()-interval '1 hour'", job.Owner).Scan(&recent); err != nil {
			return "", false, err
		}
		if recent >= 60 {
			return "", false, generationFailure(429, "批改请求过于频繁，请稍后重试。 / Too many textbook checks. Try again later.")
		}
	case "vocabulary":
		var recent int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM ai_jobs WHERE owner_key=$1 AND kind='vocabulary' AND created_at>now()-interval '1 hour'", job.Owner).Scan(&recent); err != nil {
			return "", false, err
		}
		if recent >= 30 {
			return "", false, generationFailure(429, "每小时最多准备 30 轮词汇题，请稍后重试。 / Vocabulary batch limit reached. Try again later.")
		}
	case "feedback", "refill":
		var owned bool
		if job.Kind == "feedback" {
			err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM expression_practices WHERE id=$1 AND owner_key=$2)", job.Input.PracticeID, job.Owner).Scan(&owned)
		} else {
			err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM training_sessions WHERE id=$1 AND owner_key=$2)", job.Input.SessionID, job.Owner).Scan(&owned)
		}
		if err != nil {
			return "", false, err
		}
		if !owned {
			return "", false, aiMissing()
		}
	}
	id = NewID()
	_, err = tx.ExecContext(ctx, `INSERT INTO ai_jobs(id,owner_key,kind,resource,request_hash,payload)
 VALUES($1,$2,$3,$4,$5,$6::jsonb)`, id, job.Owner, job.Kind, job.Resource, fingerprint, jsonValue(job.Input))
	if err != nil {
		return "", false, err
	}
	return id, false, tx.Commit()
}

func trainingLimit() error {
	return &APIError{Status: 429, Message: "You have reached 30 practice sessions this hour. Please try again later."}
}

func (s *Store) cancelTraining(ctx context.Context, id, owner string) error {
	tx, err := queueTransaction(ctx, s.DB, "grammar.ai.admit")
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var busy, expired bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ai_jobs WHERE resource=$3 AND finished_at IS NULL),
 expires_at<=now() OR purged_at IS NOT NULL FROM training_sessions WHERE id=$1 AND owner_key=$2 FOR UPDATE`, id, owner, "session:"+id).Scan(&busy, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return &APIError{Status: 404, Message: "Session not found."}
	}
	if err != nil {
		return err
	}
	if expired {
		return expiredError()
	}
	if busy {
		return &APIError{Status: 409, Message: "本批正在排队或生成，请交付后再暂停后续批次。"}
	}
	var runID string
	err = tx.QueryRowContext(ctx, "SELECT id FROM billing_runs WHERE session_id=$1 AND owner_key=$2 AND status='active'", id, owner).Scan(&runID)
	if err == nil {
		err = releaseBillingRun(ctx, tx, runID, "user_cancelled")
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return tx.Commit()
}

func (s *Server) submitAI(w http.ResponseWriter, r *http.Request, identity Identity, job aiJob) {
	job.Owner = identity.Owner
	id, duplicate, err := s.enqueueAI(r.Context(), job)
	if err != nil {
		var api *APIError
		if errors.As(err, &api) && (api.Code == "AI_QUEUE_FULL" || api.Code == "AI_JOB_CONFLICT") {
			w.Header().Set("Retry-After", "3")
		}
		WriteError(w, err)
		return
	}
	s.wakeAI()
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Prefer")), "respond-async") {
		writeAIPending(w, id, "queued")
		return
	}
	// Preserve the existing synchronous contract for installed clients.
	if duplicate {
		if job.Kind == "vocabulary" || job.Kind == "textbook" {
			writeAIPending(w, id, "queued")
		} else if job.Kind == "refill" {
			session, e := s.Store.GetSession(r.Context(), job.Input.SessionID, identity.Owner)
			if e != nil {
				WriteError(w, e)
				return
			}
			if session == nil {
				WriteError(w, aiMissing())
				return
			}
			w.Header().Set("Retry-After", "2")
			WriteJSON(w, 202, s.Generator.glossary.publicSession(session))
		} else if job.Kind == "training" {
			WriteError(w, &APIError{Status: 409, Code: "GENERATION_IN_PROGRESS", Message: "这次训练正在生成，请稍候重试同一请求。"})
		} else {
			w.Header().Set("Retry-After", "3")
			WriteError(w, &APIError{Status: 409, Code: "EXPRESSION_BUSY", Message: "Your scene or feedback is still being prepared. Please retry shortly."})
		}
		return
	}
	for delay := 25 * time.Millisecond; ; delay = min(delay*2, 2*time.Second) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(delay):
		}
		if s.writeAIResult(w, r.Context(), id, identity.Owner, true) {
			return
		}
	}
}

func writeAIPending(w http.ResponseWriter, id, state string) {
	w.Header().Set("Retry-After", "2")
	WriteJSON(w, http.StatusAccepted, map[string]string{"jobId": id, "state": state})
}

func (s *Server) getAIJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		WriteError(w, aiMissing())
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	s.writeAIResult(w, r.Context(), id, identity.Owner, false)
}

// Return exactly the original API's success/error shape at completion.
// Reading the resource again enforces retention and returns the latest answers.
func (s *Server) writeAIResult(w http.ResponseWriter, ctx context.Context, id, owner string, wait bool) bool {
	var kind, state, resource, code, message string
	var feedback []byte
	var status int
	err := s.Store.DB.QueryRowContext(ctx, `SELECT kind,state,COALESCE(result_id::text,''),COALESCE(status,0),
 COALESCE(error_code,''),COALESCE(error_message,''),textbook_result FROM ai_jobs WHERE id=$1 AND owner_key=$2`, id, owner).Scan(&kind, &state, &resource, &status, &code, &message, &feedback)
	if errors.Is(err, sql.ErrNoRows) {
		err = aiMissing()
	}
	if err != nil {
		WriteError(w, err)
		return true
	}
	switch state {
	case "queued", "running":
		if wait {
			return false
		}
		writeAIPending(w, id, state)
	case "failed":
		WriteError(w, &APIError{Status: status, Code: code, Message: message})
	case "done":
		if kind == "textbook" {
			WriteJSON(w, status, json.RawMessage(feedback))
		} else if kind == "vocabulary" {
			s.writeWordPractice(w, ctx, resource, owner, status)
		} else if kind == "expression" || kind == "feedback" {
			practice, e := s.Store.GetExpression(ctx, resource, owner)
			if e != nil {
				writeExpressionError(w, e)
			} else if practice == nil {
				WriteError(w, aiMissing())
			} else {
				WriteJSON(w, status, practice)
			}
		} else {
			session, e := s.Store.GetSession(ctx, resource, owner)
			if e != nil {
				WriteError(w, e)
			} else if session == nil {
				WriteError(w, aiMissing())
			} else {
				WriteJSON(w, status, s.Generator.glossary.publicSession(session))
			}
		}
	}
	return true
}
