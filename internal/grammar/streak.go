package grammar

import (
	"context"
	"net/http"
	"time"
)

type StudyStreak struct {
	CurrentDays    int     `json:"currentDays"`
	CheckedInToday bool    `json:"checkedInToday"`
	LastStudyDate  *string `json:"lastStudyDate"`
}

func studyLocation(name string) (*time.Location, error) {
	if name == "" {
		return time.UTC, nil
	}
	zone, err := time.LoadLocation(name)
	if err != nil || name == "Local" {
		return nil, &APIError{Status: 400, Message: "Invalid time zone."}
	}
	return zone, nil
}

func (s *Store) studyStreak(ctx context.Context, owner string, zone *time.Location, now time.Time) (StudyStreak, error) {
	// UNION deduplicates local dates across both activities, including archived training.
	// Counting back from the latest day, the calendar distance equals the row offset
	// only for days before the first gap.
	const query = `
		WITH study_days AS (
			SELECT (a.answered_at AT TIME ZONE $2)::date AS day
			FROM training_sessions s JOIN training_attempts a ON a.session_id = s.id
			WHERE s.owner_key = $1
			UNION
			SELECT (answered_at AT TIME ZONE $2)::date AS day
			FROM lesson_check_attempts WHERE owner_key = $1
		), ordered_days AS (
			SELECT day, MAX(day) OVER () AS latest,
			       ROW_NUMBER() OVER (ORDER BY day DESC) - 1 AS day_offset
			FROM study_days WHERE day <= $3::date
		)
		SELECT COUNT(*) FILTER (WHERE latest >= $3::date - 1 AND latest - day = day_offset),
		       COALESCE(MAX(day) = $3::date, false),
		       to_char(MAX(day), 'YYYY-MM-DD')
		FROM ordered_days`
	var result StudyStreak
	today := now.In(zone).Format(time.DateOnly)
	err := s.orm().QueryRowContext(ctx, query, owner, zone.String(), today).
		Scan(&result.CurrentDays, &result.CheckedInToday, &result.LastStudyDate)
	return result, err
}

func (s *Server) getStudyStreak(w http.ResponseWriter, r *http.Request) {
	zone, err := studyLocation(r.URL.Query().Get("timeZone"))
	if err != nil {
		WriteError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	streak, err := s.Store.studyStreak(r.Context(), identity.Owner, zone, time.Now())
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, streak)
}

type lessonAnswer struct {
	SectionID string `json:"sectionId"`
	Choice    *int   `json:"choice"`
	AttemptID string `json:"attemptId"`
	TimeZone  string `json:"timeZone"`
}

func (c *Content) validLessonAnswer(answer lessonAnswer) bool {
	if !validID(answer.AttemptID) || answer.Choice == nil || *answer.Choice < 0 {
		return false
	}
	for _, rule := range c.Rules {
		for _, section := range rule.Sections {
			if section.ID == answer.SectionID {
				return section.Check != nil && *answer.Choice < len(section.Check.Options)
			}
		}
	}
	return false
}

func (s *Server) answerLessonCheck(w http.ResponseWriter, r *http.Request) {
	var answer lessonAnswer
	if err := DecodeJSON(w, r, &answer); err != nil {
		WriteError(w, err)
		return
	}
	if !s.Content.validLessonAnswer(answer) {
		WriteError(w, &APIError{Status: 400, Message: "Select a valid lesson check answer."})
		return
	}
	zone, err := studyLocation(answer.TimeZone)
	if err != nil {
		WriteError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	ctx := r.Context()
	_, err = s.Store.orm().ExecContext(ctx, `
		INSERT INTO lesson_check_attempts (owner_key, attempt_id, section_id, choice)
		VALUES ($1, $2, $3, $4) ON CONFLICT (owner_key, attempt_id) DO NOTHING`,
		identity.Owner, answer.AttemptID, answer.SectionID, *answer.Choice)
	if err != nil {
		WriteError(w, err)
		return
	}
	streak, err := s.Store.studyStreak(ctx, identity.Owner, zone, time.Now())
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"streak": streak})
}
