package grammar

import (
	"context"
	"net/http"
	"strings"
)

func (s *Server) refillTraining(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		WriteError(w, &APIError{Status: 404, Message: "Session not found."})
		return
	}
	var input struct {
		GeneratedCount *int   `json:"generatedCount"`
		QuoteID        string `json:"quoteId"`
		Resume         bool   `json:"resume"`
	}
	if err := DecodeJSON(w, r, &input); err != nil {
		WriteError(w, err)
		return
	}
	if input.GeneratedCount == nil || *input.GeneratedCount < 0 || *input.GeneratedCount > 50 {
		WriteError(w, &APIError{Status: 400, Message: "Send the number of questions already loaded."})
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	id = strings.ToLower(id)
	s.submitAI(w, r, identity, aiJob{
		Kind: "refill", Resource: "session:" + id,
		Input: aiInput{SessionID: id, GeneratedCount: *input.GeneratedCount, QuoteID: input.QuoteID, Resume: input.Resume},
	})
}

// The queue serializes this session with pause requests. Re-read the cursor
// after dequeue so grading can continue while this job waits.
func (s *Server) runRefill(ctx context.Context, identity Identity, job *aiJob) (string, int, error) {
	input := job.Input
	id := input.SessionID
	session, err := s.Store.GetSession(ctx, id, identity.Owner)
	if err != nil {
		return "", 0, err
	}
	if session == nil {
		return "", 0, &APIError{Status: 404, Message: "Session not found."}
	}
	status := http.StatusOK
	err = func() error {
		available := len(session.Questions)
		// Retried polling requests must not create an extra batch after another
		// client has already appended one using the same cursor.
		if available > input.GeneratedCount || available >= session.QuestionCount {
			return nil
		}
		if available < input.GeneratedCount {
			return &APIError{Status: 409, Message: "Reload the training to synchronize its questions."}
		}
		answered := map[string]bool{}
		for _, attempt := range session.Attempts {
			answered[attempt.QuestionID] = true
		}
		remaining := 0
		for _, question := range session.Questions {
			if !answered[question.ID] {
				remaining++
			}
		}
		if remaining > 2 && input.QuoteID == "" && !input.Resume {
			return nil
		}
		if session.GenerationPlan == nil {
			return &APIError{Status: 409, Message: "This training has no remaining generation plan. Start a new training."}
		}
		plan := session.GenerationPlan.Input
		plan.Allocation = session.GenerationPlan.Allocation
		plan.vocabulary = session.GenerationPlan.Vocabulary
		plan.deferred = session.GenerationPlan.Deferred
		plan.awaitingStructure = session.GenerationPlan.AwaitingStructure
		// Older failed sessions have no per-position retry history. With a
		// saved queue, only its failed slots get the smaller retry budget.
		plan.retryWindow = session.GenerationStatus == "failed" && len(plan.deferred) == 0
		quote, err := s.prepareRefillBilling(ctx, identity, session, input.QuoteID)
		if err != nil {
			return err
		}
		if remaining > 2 {
			return nil
		}
		ctx, err = s.billingContext(ctx, quote)
		if err != nil {
			return err
		}
		if err := s.Store.SetGenerationState(ctx, id, identity.Owner, "generating", ""); err != nil {
			return err
		}
		job.refillRunID = quote.ID
		batch, err := s.generateBatch(ctx, plan, identity.Owner, session.Questions, session.GenerationPlan.Remaining)
		if err != nil {
			// No append transaction runs when the whole window fails. Pass
			// the new queue and any unvisited legacy drafts to the lease holder.
			job.refillDeferred = batch.deferred
			if len(plan.awaitingStructure) > 0 || len(batch.awaitingStructure) > 0 {
				job.awaitingStructure = batch.awaitingStructure
			}
			return err
		}
		if len(batch.questions) == 0 {
			return &APIError{Status: 409, Message: "The generation plan is inconsistent. Please reload the training."}
		}
		if err = s.Store.appendGenerated(ctx, id, identity.Owner, available, batch); err != nil {
			return err
		}
		s.history.record(batch.questions)
		status = http.StatusCreated
		return nil
	}()
	return id, status, err
}
