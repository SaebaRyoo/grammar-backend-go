package grammar

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/rs/zerolog/log"
)

func writeExpressionError(w http.ResponseWriter, err error) {
	var databaseError interface{ SQLState() string }
	if errors.As(err, &databaseError) && databaseError.SQLState() == "42P01" {
		log.Error().Str("sqlState", databaseError.SQLState()).Msg("Expression practice schema is missing; run database migrations")
		err = &APIError{
			Status:  http.StatusServiceUnavailable,
			Code:    "EXPRESSION_NOT_READY",
			Message: "场景表达尚未完成初始化，请联系管理员完成服务更新后重试。 / Expression practice is not ready. Please ask the administrator to finish the service update.",
		}
	}
	WriteError(w, err)
}

func (s *Server) createExpression(w http.ResponseWriter, r *http.Request) {
	var input ExpressionInput
	if err := DecodeJSON(w, r, &input); err != nil {
		writeExpressionError(w, err)
		return
	}
	if err := validateExpressionInput(&input); err != nil {
		writeExpressionError(w, err)
		return
	}
	if _, err := s.Generator.endpoint(input.Provider); err != nil {
		writeExpressionError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		writeExpressionError(w, err)
		return
	}
	s.submitAI(w, r, identity, aiJob{Kind: "expression", Resource: "expression:" + identity.Owner, Input: aiInput{Scene: &input}})
}

func (s *Server) runExpression(ctx context.Context, job *aiJob) (string, int, error) {
	practice, err := s.Store.reserveQueuedScene(ctx, job)
	if err != nil {
		return "", 0, err
	}
	if practice.Task != nil {
		return practice.ID, http.StatusOK, nil
	}
	practice.Task, err = s.Generator.expressionTask(ctx, practice.Input)
	if err != nil {
		return "", 0, err
	}
	return practice.ID, http.StatusCreated, s.Store.saveExpressionTask(ctx, practice)
}

func (s *Server) getExpression(w http.ResponseWriter, r *http.Request) {
	if !validID(r.PathValue("id")) {
		WriteError(w, &APIError{Status: 404, Message: "Scene not found."})
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		writeExpressionError(w, err)
		return
	}
	practice, err := s.Store.GetExpression(r.Context(), r.PathValue("id"), identity.Owner)
	if err != nil {
		writeExpressionError(w, err)
		return
	}
	if practice == nil {
		WriteError(w, &APIError{Status: 404, Message: "Scene not found."})
		return
	}
	WriteJSON(w, http.StatusOK, practice)
}

func (s *Server) reviewExpression(w http.ResponseWriter, r *http.Request) {
	if !validID(r.PathValue("id")) {
		WriteError(w, &APIError{Status: 404, Message: "Scene not found."})
		return
	}
	var input struct {
		Text string `json:"text"`
	}
	if err := DecodeJSON(w, r, &input); err != nil {
		writeExpressionError(w, err)
		return
	}
	answer, err := normalizeExpressionAnswer(input.Text)
	if err != nil {
		writeExpressionError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		writeExpressionError(w, err)
		return
	}
	s.submitAI(w, r, identity, aiJob{Kind: "feedback", Resource: "expression:" + identity.Owner,
		Input: aiInput{PracticeID: strings.ToLower(r.PathValue("id")), Answer: answer}})
}

func (s *Server) runFeedback(ctx context.Context, owner string, input aiInput) (string, int, error) {
	practice, err := s.Store.GetExpression(ctx, input.PracticeID, owner)
	if err != nil {
		return "", 0, err
	}
	if practice == nil {
		return "", 0, &APIError{Status: 404, Message: "Scene not found."}
	}
	if practice.Task == nil {
		return "", 0, &APIError{Status: 409, Message: "Finish generating this scene before writing."}
	}
	if practice.Answer == input.Answer && practice.Feedback != nil {
		return practice.ID, http.StatusOK, nil
	}
	if practice.ReviewCount >= 5 {
		return "", 0, &APIError{Status: 429, Code: "EXPRESSION_REVIEW_LIMIT", Message: "You have reviewed five versions of this response. Start a new scene to continue."}
	}
	feedback, err := s.Generator.expressionFeedback(ctx, practice, input.Answer)
	if err != nil {
		return "", 0, err
	}
	return practice.ID, http.StatusOK, s.Store.saveExpressionFeedback(ctx, practice, input.Answer, feedback)
}
