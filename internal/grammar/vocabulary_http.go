package grammar

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
)

func (s *Server) vocabularyIndex(w http.ResponseWriter, r *http.Request) {
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	progress, err := wordProgressFor(r.Context(), s.Store.DB, identity.Owner, "", "")
	if err != nil {
		WriteError(w, err)
		return
	}
	var active string
	err = s.Store.DB.QueryRowContext(r.Context(), `SELECT id FROM vocabulary_practices v
 WHERE owner_key=$1 AND expires_at>now() AND target>(SELECT count(*) FROM vocabulary_answers WHERE session_id=v.id)
 ORDER BY created_at DESC LIMIT 1`, identity.Owner).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		WriteError(w, err)
		return
	}
	providers := []string{}
	for _, id := range []string{"deepseek", "openai"} {
		if _, e := s.Generator.endpoint(id); e == nil {
			providers = append(providers, id)
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	WriteJSON(w, 200, map[string]any{"sources": s.Generator.WordSources, "scenes": vocabularyScenes, "progress": progress, "active": active, "providers": providers})
}

func (s *Server) createVocabulary(w http.ResponseWriter, r *http.Request) {
	var in wordInput
	if err := DecodeJSON(w, r, &in); err != nil {
		WriteError(w, err)
		return
	}
	book, err := s.Generator.wordBook(in)
	if err != nil {
		WriteError(w, err)
		return
	}
	if _, err = s.Generator.endpoint(in.Provider); err != nil {
		WriteError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	id, err := s.Store.createWordPractice(r.Context(), identity.Owner, in, book)
	if err != nil {
		WriteError(w, err)
		return
	}
	s.writeWordPractice(w, r.Context(), id, identity.Owner, 201)
}

func (s *Server) writeWordPractice(w http.ResponseWriter, ctx context.Context, id, owner string, status int) {
	p, err := s.Store.wordPractice(ctx, id, owner)
	if err != nil {
		WriteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	WriteJSON(w, status, p.public())
}

func (s *Server) vocabularySession(w http.ResponseWriter, r *http.Request) {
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
	p, err := s.Store.wordPractice(r.Context(), id, identity.Owner)
	if err != nil {
		WriteError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if r.Method == "GET" {
		WriteJSON(w, 200, p.public())
		return
	}
	if r.PathValue("action") == "answer" {
		var in struct {
			QuestionID string `json:"questionId"`
			Answer     string `json:"answer"`
		}
		if err = DecodeJSON(w, r, &in); err == nil {
			err = s.Store.submitWordAnswer(r.Context(), p, identity.Owner, in.QuestionID, in.Answer)
		}
		if err != nil {
			WriteError(w, err)
			return
		}
		s.writeWordPractice(w, r.Context(), id, identity.Owner, 200)
		return
	}
	if r.PathValue("action") != "refill" {
		WriteError(w, aiMissing())
		return
	}
	var in struct {
		Count *int `json:"generatedCount"`
	}
	if err = DecodeJSON(w, r, &in); err != nil {
		WriteError(w, err)
		return
	}
	if in.Count == nil || *in.Count < 0 || *in.Count > len(p.Questions) {
		WriteError(w, generationFailure(400, "Invalid generated count."))
		return
	}
	if !p.needsWords(*in.Count) {
		WriteJSON(w, 200, p.public())
		return
	}
	s.submitAI(w, r, identity, aiJob{Kind: "vocabulary", Resource: "vocabulary:" + p.ID, Input: aiInput{SessionID: p.ID, GeneratedCount: *in.Count}})
}

func (p *wordPractice) needsWords(cursor int) bool {
	return len(p.Questions) == cursor && len(p.Remaining) > 0 && len(p.Questions)-len(p.Responses) <= 2
}

func (s *Server) runVocabulary(ctx context.Context, job *aiJob) (string, int, error) {
	p, err := s.Store.wordPractice(ctx, job.Input.SessionID, job.Owner)
	if err != nil {
		return "", 0, err
	}
	if !p.needsWords(job.Input.GeneratedCount) {
		return p.ID, 200, nil
	}
	approved, remaining, err := s.Generator.wordBatch(ctx, p)
	if err != nil {
		return "", 0, err
	}
	// Do not hold a row lock during inference. A reclaimed worker cannot append
	// after a newer lease, and a concurrent answer is never overwritten.
	res, err := s.Store.DB.ExecContext(ctx, `UPDATE vocabulary_practices v
 SET questions=questions||$1::jsonb,remaining=$2::jsonb
 FROM ai_jobs j WHERE v.id=$3 AND jsonb_array_length(v.questions)=$4 AND v.expires_at>now()
 AND j.id=$5 AND j.lease_id=$6 AND j.owner_key=v.owner_key`, jsonValue(approved), jsonValue(remaining), p.ID, len(p.Questions), job.ID, job.Lease)
	if err != nil {
		return "", 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return "", 0, aiMissing()
	}
	return p.ID, 201, nil
}
