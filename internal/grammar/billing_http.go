package grammar

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

func (s *Server) mountBilling(api *gin.RouterGroup) {
	api.POST("/billing/quotes", wrapHTTP(s.quoteTraining))
	api.GET("/billing/account", wrapHTTP(s.billingAccount))
	api.GET("/billing/ledger", wrapHTTP(s.billingLedger))
	api.POST("/training/:id/billing/cancel", wrapHTTP(s.cancelTrialGeneration))
}
func (s *Server) quoteTraining(w http.ResponseWriter, r *http.Request) {
	var request struct {
		TrainingInput
		SessionID string `json:"sessionId"`
	}
	if err := DecodeJSON(w, r, &request); err != nil {
		WriteError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	input, start := request.TrainingInput, 0
	if request.SessionID != "" {
		if !validID(request.SessionID) {
			WriteError(w, &APIError{Status: 404, Message: "训练不存在。"})
			return
		}
		session, e := s.Store.GetSession(r.Context(), request.SessionID, identity.Owner)
		if e != nil {
			WriteError(w, e)
			return
		}
		if session == nil || session.GenerationPlan == nil || len(session.Questions) >= session.QuestionCount {
			WriteError(w, &APIError{Status: 409, Message: "该训练没有待生成的后续题目。"})
			return
		}
		input = session.GenerationPlan.Input
		start = len(session.Questions)
	}
	if err = normalizeInput(&input, s.Content); err != nil {
		WriteError(w, err)
		return
	}
	if input.Provider == "bank" {
		unlimited, err := s.Store.hasUnlimitedCredits(r.Context(), identity)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteJSON(w, 200, gin.H{"mode": "free", "maxCredits": 0, "unlimitedCredits": unlimited})
		return
	}
	quote, err := s.newBillingQuote(r.Context(), identity, input, request.SessionID, start)
	if err != nil {
		WriteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	WriteJSON(w, 201, quote)
}

func (s *Server) createTrialTraining(w http.ResponseWriter, r *http.Request, input TrainingInput, identity Identity, quoteID string) {
	if quoteID == "" {
		quote, err := s.newBillingQuote(r.Context(), identity, input, "", 0)
		if err != nil {
			WriteError(w, err)
			return
		}
		quoteID = quote.ID
	}
	if !validID(quoteID) {
		WriteError(w, &APIError{Status: 400, Message: "试算编号无效。"})
		return
	}
	s.submitAI(w, r, identity, aiJob{
		Kind: "training", Resource: "quote:" + strings.ToLower(quoteID),
		Input: aiInput{QuoteID: strings.ToLower(quoteID), Plan: &GenerationPlan{
			Input: input, Allocation: input.Allocation, Vocabulary: input.vocabulary,
		}},
	})
}

func (s *Server) runTraining(ctx context.Context, identity Identity, job aiInput) (string, int, error) {
	input := job.Plan.Input
	input.Allocation, input.vocabulary = job.Plan.Allocation, job.Plan.Vocabulary
	quote, err := s.Store.startBillingRun(ctx, job.QuoteID, identity.Owner, input, "", 0)
	if err != nil {
		return "", 0, err
	}
	existing, err := s.Store.GetSession(ctx, quote.SessionID, identity.Owner)
	if err != nil {
		return "", 0, err
	}
	if existing == nil {
		if quote.Model != s.billingModel(input.Provider) {
			return "", 0, &APIError{Status: 409, Code: "QUOTE_CHANGED", Message: "模型配置已变化，请重新获取积分试算。"}
		}
		ctx, err = s.billingContext(ctx, quote)
		if err != nil {
			return "", 0, err
		}
		if _, err = s.generateTraining(ctx, input, identity, quote.SessionID); err != nil {
			return "", 0, err
		}
	}
	return quote.SessionID, http.StatusCreated, nil
}

func (s *Server) prepareRefillBilling(ctx context.Context, identity Identity, session *Session, quoteID string) (BillingQuote, error) {
	if err := s.Store.expireBillingRuns(ctx, identity.Owner); err != nil {
		return BillingQuote{}, err
	}
	var activeID, priceID, model string
	var covered bool
	err := s.Store.DB.QueryRowContext(ctx, `SELECT r.id,q.price_id,q.model,q.unlimited_credits FROM billing_runs r JOIN billing_quotes q ON q.id=r.id
		WHERE r.session_id=$1 AND r.status='active' AND r.expires_at>now()`, session.ID).Scan(&activeID, &priceID, &model, &covered)
	if err == nil {
		if quoteID != "" && quoteID != activeID {
			return BillingQuote{}, &APIError{Status: 409, Message: "已有生效的试算，请刷新训练。"}
		}
		unlimited, e := s.Store.hasUnlimitedCredits(ctx, identity)
		if e != nil {
			return BillingQuote{}, e
		}
		modelChanged := model != s.billingModel(session.Provider)
		if !modelChanged && (!unlimited || covered) {
			return BillingQuote{ID: activeID, SessionID: session.ID, PriceID: priceID, Start: len(session.Questions), UnlimitedCredits: covered}, nil
		}
		reason := "entitlement_changed"
		if modelChanged {
			reason = "model_changed"
		}
		if err = s.Store.releaseBillingRun(ctx, activeID, reason); err != nil {
			return BillingQuote{}, err
		}
		if !unlimited {
			return BillingQuote{}, &APIError{Status: 409, Code: "BILLING_CONFIRMATION_REQUIRED", Message: "模型配置已调整，请重新确认后续试算。"}
		}
		// Preserve settled history and the old quote snapshot; only future batches
		// move to a fresh zero-credit run after the account entitlement is granted.
		quoteID = ""
	} else if !errors.Is(err, sql.ErrNoRows) {
		return BillingQuote{}, err
	}
	var billed bool
	if err = s.Store.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM billing_runs WHERE session_id=$1)", session.ID).Scan(&billed); err != nil {
		return BillingQuote{}, err
	}
	if quoteID == "" && billed {
		unlimited, e := s.Store.hasUnlimitedCredits(ctx, identity)
		if e != nil {
			return BillingQuote{}, e
		}
		if !unlimited {
			return BillingQuote{}, &APIError{Status: 409, Code: "BILLING_CONFIRMATION_REQUIRED", Message: "后续试算额度已释放，请重新确认后继续生成。"}
		}
	}
	input := session.GenerationPlan.Input
	if err = normalizeInput(&input, s.Content); err != nil {
		return BillingQuote{}, err
	}
	if quoteID == "" {
		quote, e := s.newBillingQuote(ctx, identity, input, session.ID, len(session.Questions))
		if e != nil {
			return quote, e
		}
		// Recheck the quote's database-backed snapshot before starting a new run.
		// A revocation between the entitlement read and quote creation must not
		// silently start a priced run without confirmation.
		if billed && !quote.UnlimitedCredits {
			return BillingQuote{}, &APIError{Status: 409, Code: "BILLING_CONFIRMATION_REQUIRED", Message: "账号积分权益已变化，请重新确认后续试算。"}
		}
		quoteID = quote.ID
	}
	if !validID(quoteID) {
		return BillingQuote{}, &APIError{Status: 400, Message: "试算编号无效。"}
	}
	quote, err := s.Store.startBillingRun(ctx, quoteID, identity.Owner, input, session.ID, len(session.Questions))
	if err == nil && quote.Model != s.billingModel(input.Provider) {
		_ = s.Store.releaseBillingRun(ctx, quote.ID, "model_changed")
		return quote, &APIError{Status: 409, Code: "BILLING_CONFIRMATION_REQUIRED", Message: "模型配置已调整，请重新获取试算。"}
	}
	return quote, err
}
func (s *Server) cancelTrialGeneration(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		WriteError(w, &APIError{Status: 404, Message: "训练不存在。"})
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	if err := s.Store.cancelTraining(r.Context(), strings.ToLower(id), identity.Owner); err != nil {
		WriteError(w, err)
		return
	}
	session, err := s.Store.GetSession(r.Context(), id, identity.Owner)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, 200, s.Generator.glossary.publicSession(session))
}

func (s *Server) billingAccount(w http.ResponseWriter, r *http.Request) {
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	if err = s.Store.expireBillingRuns(r.Context(), identity.Owner); err != nil {
		WriteError(w, err)
		return
	}
	var settled, held, released, sessions int
	unlimited, err := s.Store.hasUnlimitedCredits(r.Context(), identity)
	if err != nil {
		WriteError(w, err)
		return
	}
	err = s.Store.DB.QueryRowContext(r.Context(), `SELECT COALESCE(SUM(settled_credits),0),COALESCE(SUM(remaining_credits),0),
		COALESCE(SUM(released_credits),0),COUNT(DISTINCT session_id) FROM billing_runs WHERE owner_key=$1`, identity.Owner).Scan(&settled, &held, &released, &sessions)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, 200, gin.H{"mode": "trial", "authenticated": identity.User != nil, "settledCredits": settled, "heldCredits": held, "releasedCredits": released, "sessions": sessions, "unlimitedCredits": unlimited})
}
func (s *Server) billingLedger(w http.ResponseWriter, r *http.Request) {
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	page, err := billingPage(r)
	if err != nil {
		WriteError(w, err)
		return
	}
	items, more, err := s.Store.billingLedgerItems(r.Context(), identity.Owner, "", page)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, 200, gin.H{"mode": "trial", "items": items, "hasMore": more, "page": page})
}
