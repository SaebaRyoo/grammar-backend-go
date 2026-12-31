package grammar

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

type aiQueue struct {
	ctx                context.Context
	cancel             context.CancelFunc
	admit              chan struct{}
	mu                 sync.Mutex
	dispatching, again bool
	workers            sync.WaitGroup
}

// On-demand dispatch avoids one goroutine per waiting job. The periodic scan
// also finds work left by a stopped replica, even before the next HTTP request.
func (s *Server) StartAIQueue() {
	s.queue.workers.Go(func() {
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			s.wakeAI()
			select {
			case <-s.queue.ctx.Done():
				return
			case <-tick.C:
			}
		}
	})
}

func (s *Server) StopAIQueue() {
	q := &s.queue
	q.mu.Lock()
	q.cancel()
	q.mu.Unlock()
	q.workers.Wait()
}

func (s *Server) wakeAI() {
	q := &s.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		return
	}
	if q.dispatching {
		q.again = true
		return
	}
	q.dispatching = true
	q.workers.Go(func() {
		for {
			job, err := s.claimAI(q.ctx)
			if err != nil && q.ctx.Err() == nil {
				log.Error().Err(err).Msg("AI queue claim failed")
			}
			if job != nil {
				q.workers.Go(func() { s.executeAI(*job); s.wakeAI() })
				continue
			}
			q.mu.Lock()
			if !q.again || q.ctx.Err() != nil {
				q.dispatching = false
				q.mu.Unlock()
				return
			}
			q.again = false
			q.mu.Unlock()
		}
	})
}

// Serialize only the short scheduling decision across replicas. Each training
// job can issue five parallel calls; a draft finishes before its review starts.
// Reserve the whole window so overlapping batches cannot exceed the shared cap.
// Strict FIFO keeps a stream of small requests from starving a larger batch.
func (s *Server) claimAI(ctx context.Context) (*aiJob, error) {
	tx, err := queueTransaction(ctx, s.Store.DB, "grammar.ai.claim")
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	job := aiJob{Lease: NewID()}
	err = tx.QueryRowContext(ctx, `WITH next AS (
   SELECT id, CASE WHEN kind IN ('training','refill','vocabulary') THEN LEAST(5,$1::int) ELSE 1 END AS cost
   FROM ai_jobs WHERE finished_at IS NULL AND (state='queued' OR lease_until<=now())
   ORDER BY created_at,id LIMIT 1 FOR UPDATE
 ), used AS (
   SELECT COALESCE(SUM(slots),0) AS total FROM ai_jobs WHERE finished_at IS NULL AND lease_until>now()
 )
 UPDATE ai_jobs j SET state='running',lease_id=$2,lease_until=now()+interval '3 minutes',slots=next.cost
 FROM next,used WHERE j.id=next.id AND used.total+next.cost<=$1
 RETURNING j.id,j.owner_key,j.kind,j.payload`, s.Config.AIConcurrency, job.Lease).
		Scan(&job.ID, &job.Owner, &job.Kind, newJSONScan(&job.Input))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &job, nil
}

func (s *Server) performAI(ctx context.Context, job *aiJob) (result string, status int, err error) {
	defer func() {
		if recover() != nil {
			log.Error().Str("kind", job.Kind).Msg("AI job panic")
			err = errors.New("AI job interrupted")
		}
	}()
	identity := Identity{Owner: job.Owner}
	if id, ok := strings.CutPrefix(job.Owner, "user:"); ok {
		identity.User = &User{ID: id}
	}
	switch job.Kind {
	case "training":
		return s.runTraining(ctx, identity, job.Input)
	case "refill":
		return s.runRefill(ctx, identity, job)
	case "vocabulary":
		return s.runVocabulary(ctx, job)
	case "expression":
		return s.runExpression(ctx, job)
	case "textbook":
		return s.runTextbook(ctx, job)
	case "feedback":
		return s.runFeedback(ctx, job.Owner, job.Input)
	default:
		return "", 0, errors.New("invalid AI job type")
	}
}

func (s *Server) executeAI(job aiJob) {
	// Job deadlines begin at claim, not while waiting. The lease outlives the
	// deadline and cleanup, so a crashed worker can be replaced safely.
	ctx, cancel := context.WithTimeout(s.queue.ctx, 150*time.Second)
	defer cancel()
	result, status, err := s.performAI(ctx, &job)
	save, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err = s.finishAI(save, job, result, status, err); err != nil {
		log.Error().Err(err).Str("kind", job.Kind).Msg("AI job will be recovered after its lease expires")
	}
}

func (s *Server) finishAI(ctx context.Context, job aiJob, result string, status int, workErr error) error {
	db := s.Store.DB
	state, code, message := "done", "", ""
	if workErr != nil {
		state, status, message = "failed", 503, "服务暂时不可用，请稍后再试。 / The service is temporarily unavailable."
		var api *APIError
		if errors.As(workErr, &api) {
			status, code, message = api.Status, api.Code, api.Message
		} else {
			if s.queue.ctx.Err() == nil {
				log.Error().Str("kind", job.Kind).Msg("AI job failed")
			}
		}
	}
	// Keep the same ticket and reservation on shutdown, or if an ownership
	// check failed because the guest logged in after this job was claimed.
	stopping := s.queue.ctx.Err() != nil
	if workErr != nil && (stopping || status == 404 && strings.HasPrefix(job.Owner, "guest:")) {
		requeued, err := db.ExecContext(ctx, `UPDATE ai_jobs SET state='queued',lease_id=NULL,lease_until=NULL,slots=0
   WHERE id=$1 AND lease_id=$2 AND ($3 OR owner_key<>$4)`, job.ID, job.Lease, stopping, job.Owner)
		if err != nil {
			return err
		}
		if n, err := requeued.RowsAffected(); err != nil || n == 1 || stopping {
			return err
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var textbookResult any
	if workErr == nil && job.textbookResult != nil {
		textbookResult = jsonValue(job.textbookResult)
	}
	updated, err := tx.ExecContext(ctx, `UPDATE ai_jobs SET state=$3,status=$4,result_id=NULLIF($5,'')::uuid,error_code=$6,error_message=$7,
 textbook_result=$8::jsonb,payload=NULL,lease_id=NULL,lease_until=NULL,slots=0,finished_at=now()
 WHERE id=$1 AND lease_id=$2`, job.ID, job.Lease, state, status, result, code, message, textbookResult)
	if err != nil {
		return err
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		return err
	}
	// The lease check above also fences billing and generation state. A
	// replaced worker must never release the new worker's active reservation.
	if workErr != nil && job.refillRunID != "" {
		reason := "The next batch could not be generated. Your answers are saved; please retry."
		patch := map[string]any{}
		switch code {
		case "AI_REVIEW_FAILED", "AI_QUESTION_RETRY":
			// Rotate rejected slots even when nothing was delivered. Leave
			// the outstanding quota and queue intact on transport failures.
			if len(job.refillDeferred) > 0 {
				patch["deferred"] = job.refillDeferred
			}
			reason = message
		case "AI_PROVIDER_UNAVAILABLE":
			reason = message
		}
		if job.awaitingStructure != nil {
			patch["awaitingStructure"] = job.awaitingStructure
		}
		if _, err = tx.ExecContext(ctx, `UPDATE training_sessions SET generation_status='failed',generation_error=$2,
 generation_plan=generation_plan || $3::jsonb
 WHERE id=$1 AND expires_at>now() AND purged_at IS NULL
 AND (SELECT count(*) FROM training_questions WHERE session_id=$1)=$4`, job.Input.SessionID, reason, jsonValue(patch), job.Input.GeneratedCount); err != nil {
			return err
		}
		if err = releaseBillingRun(ctx, tx, job.refillRunID, "generation_failed"); err != nil {
			return err
		}
	}
	if workErr != nil && job.Kind == "training" {
		// Never release a delivered session's remaining credit on a read/retry failure.
		var delivered bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM billing_runs r JOIN training_sessions s ON s.id=r.session_id WHERE r.id=$1)`, job.Input.QuoteID).Scan(&delivered); err != nil {
			return err
		}
		if !delivered {
			if err = releaseBillingRun(ctx, tx, job.Input.QuoteID, "generation_failed"); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
