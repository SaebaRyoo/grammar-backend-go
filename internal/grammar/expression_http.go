package grammar

import "net/http"

func (s *Server) expressionAction(w http.ResponseWriter, r *http.Request, owner string, action func() error) error {
	s.expressionOnce.Do(func() { s.expressionSlots = make(chan struct{}, 2) })
	select {
	case s.expressionSlots <- struct{}{}:
		defer func() { <-s.expressionSlots }()
	default:
		w.Header().Set("Retry-After", "3")
		return &APIError{Status: 429, Code: "EXPRESSION_BUSY", Message: "The expression service is busy. Please retry shortly."}
	}
	err := s.Store.withExpressionLock(r.Context(), owner, action)
	if api, ok := err.(*APIError); ok && api.Code == "EXPRESSION_BUSY" {
		w.Header().Set("Retry-After", "3")
	}
	return err
}

func (s *Server) createExpression(w http.ResponseWriter, r *http.Request) {
	var input ExpressionInput
	if err := DecodeJSON(w, r, &input); err != nil {
		WriteError(w, err)
		return
	}
	if err := validateExpressionInput(&input); err != nil {
		WriteError(w, err)
		return
	}
	if _, err := s.Generator.endpoint(input.Provider); err != nil {
		WriteError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	var practice *ExpressionPractice
	status := http.StatusOK
	err = s.expressionAction(w, r, identity.Owner, func() error {
		var err error
		practice, err = s.Store.reserveExpression(r.Context(), identity.Owner, input)
		if err != nil || practice.Task != nil {
			return err
		}
		practice.Task, err = s.Generator.expressionTask(r.Context(), input)
		if err != nil {
			return err
		}
		if err = s.Store.saveExpressionTask(r.Context(), practice); err != nil {
			return err
		}
		status = http.StatusCreated
		return nil
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, status, practice)
}

func (s *Server) getExpression(w http.ResponseWriter, r *http.Request) {
	if !validID(r.PathValue("id")) {
		WriteError(w, &APIError{Status: 404, Message: "Scene not found."})
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	practice, err := s.Store.GetExpression(r.Context(), r.PathValue("id"), identity.Owner)
	if err != nil {
		WriteError(w, err)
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
		WriteError(w, err)
		return
	}
	answer, err := normalizeExpressionAnswer(input.Text)
	if err != nil {
		WriteError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	var practice *ExpressionPractice
	err = s.expressionAction(w, r, identity.Owner, func() error {
		var err error
		practice, err = s.Store.GetExpression(r.Context(), r.PathValue("id"), identity.Owner)
		if err != nil {
			return err
		}
		if practice == nil {
			return &APIError{Status: 404, Message: "Scene not found."}
		}
		if practice.Task == nil {
			return &APIError{Status: 409, Message: "Finish generating this scene before writing."}
		}
		if practice.Answer == answer && practice.Feedback != nil {
			return nil
		}
		if practice.ReviewCount >= 5 {
			return &APIError{Status: 429, Code: "EXPRESSION_REVIEW_LIMIT", Message: "You have reviewed five versions of this response. Start a new scene to continue."}
		}
		feedback, err := s.Generator.expressionFeedback(r.Context(), practice, answer)
		if err != nil {
			return err
		}
		return s.Store.saveExpressionFeedback(r.Context(), practice, answer, feedback)
	})
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, practice)
}
