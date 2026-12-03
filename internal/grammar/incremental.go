package grammar

import (
	"context"
	"net/http"
	"time"
)

// refillTraining is an on-demand generation job. The advisory lock lives on a
// separate connection, so learners can still grade buffered questions while the
// model runs. The persisted plan survives reloads/restarts and freezes quotas.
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
	// Each generation advisory lock reserves one DB connection. Leave room in
	// the pool for grading and the short append transaction, even under load.
	s.refillOnce.Do(func() { s.refillSlots = make(chan struct{}, 2) })
	select {
	case s.refillSlots <- struct{}{}:
		defer func() { <-s.refillSlots }()
	default:
		session, err := s.Store.GetSession(r.Context(), id, identity.Owner)
		if err != nil {
			WriteError(w, err)
			return
		}
		if session == nil {
			WriteError(w, &APIError{Status: 404, Message: "Session not found."})
			return
		}
		w.Header().Set("Retry-After", "2")
		WriteJSON(w, http.StatusAccepted, PublicSession(session))
		return
	}
	status := http.StatusOK
	locked, err := s.Store.WithGenerationLock(r.Context(), id, identity.Owner, func(ctx context.Context, session *Session) (workErr error) {
		available := len(session.Questions)
		// Retried polling requests must not create an extra batch after another
		// client has already appended one using the same cursor.
		if available > *input.GeneratedCount || available >= session.QuestionCount {
			return nil
		}
		if available < *input.GeneratedCount {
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
		plan.scenarioCards = session.GenerationPlan.ScenarioCards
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
		defer func() {
			if workErr == nil {
				return
			}
			state, message := "failed", "The next batch could not be generated. Your answers are saved; please retry."
			// Leaving the page is not a model failure. Allow automatic resume.
			if ctx.Err() != nil {
				state, message = "pending", ""
			}
			save, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.Store.SetGenerationState(save, id, identity.Owner, state, message)
			_ = s.Store.releaseBillingRun(save, quote.ID, "generation_failed")
		}()
		questions, err := s.Generator.GenerateNext(ctx, plan, session.Questions)
		if err != nil {
			return err
		}
		if len(questions) == 0 {
			return &APIError{Status: 409, Message: "The generation plan is inconsistent. Please reload the training."}
		}
		if err = s.Store.AppendGenerated(ctx, id, identity.Owner, available, questions); err != nil {
			return err
		}
		status = http.StatusCreated
		return nil
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	session, err := s.Store.GetSession(r.Context(), id, identity.Owner)
	if err != nil {
		WriteError(w, err)
		return
	}
	if session == nil {
		WriteError(w, &APIError{Status: 404, Message: "Session not found."})
		return
	}
	if !locked {
		status = http.StatusAccepted
		w.Header().Set("Retry-After", "2")
	}
	WriteJSON(w, status, PublicSession(session))
}
