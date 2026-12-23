package grammar

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

type wordPractice struct {
	ID        string
	Input     wordInput
	Target    int
	Remaining []wordTarget
	Questions []wordQuestion
	Responses map[string]string
	ExpiresAt time.Time
}

// Send no answer, explanation, neighbours or target before submission. The
// base in a word formation task is a necessary part of the question.
func (p *wordPractice) public() map[string]any {
	items := make([]map[string]any, 0, len(p.Questions))
	for _, q := range p.Questions {
		item := map[string]any{"id": q.ID, "mode": q.Target.Mode, "sentence": q.Sentence, "options": q.Options}
		if q.Target.Mode == "form" {
			item["base"] = q.Target.Word
		}
		if answer, ok := p.Responses[q.ID]; ok {
			item["result"] = map[string]any{"response": answer, "correct": q.accepts(answer), "answers": q.Answers, "explanation": q.Explanation, "zh": q.Zh, "word": q.Target.Word, "unit": q.Target.Unit}
		}
		items = append(items, item)
	}
	return map[string]any{"id": p.ID, "input": p.Input, "count": p.Target, "questions": items, "expiresAt": p.ExpiresAt}
}

func (s *Store) wordPractice(ctx context.Context, id, owner string) (*wordPractice, error) {
	p := &wordPractice{ID: id, Responses: map[string]string{}}
	err := s.DB.QueryRowContext(ctx, `SELECT input,target,remaining,questions,expires_at,
  COALESCE((SELECT jsonb_object_agg(question_id,response) FROM vocabulary_answers WHERE session_id=v.id),'{}'::jsonb)
  FROM vocabulary_practices v WHERE id=$1 AND owner_key=$2`, id, owner).Scan(newJSONScan(&p.Input), &p.Target, newJSONScan(&p.Remaining), newJSONScan(&p.Questions), &p.ExpiresAt, newJSONScan(&p.Responses))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, aiMissing()
	}
	if err != nil {
		return nil, err
	}
	if !p.ExpiresAt.After(time.Now()) {
		return nil, generationFailure(410, "本次练习已过期，词汇记录仍保留。 / Session expired. Word progress is saved.")
	}
	return p, nil
}

// The most recent result determines the review list. The unit disambiguates
// identical spellings used in different lessons or senses.
func wordProgressFor(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, owner, source, book string) ([]wordProgress, error) {
	rows, err := db.QueryContext(ctx, `SELECT v.input->>'source',v.input->>'book',a.unit,a.word,
 count(*),count(*) FILTER (WHERE a.correct),NOT (array_agg(a.correct ORDER BY a.answered_at DESC,a.question_id))[1]
 FROM vocabulary_answers a JOIN vocabulary_practices v ON a.session_id=v.id
 WHERE v.owner_key=$1 AND ($2='' OR v.input->>'source'=$2) AND ($3='' OR v.input->>'book'=$3)
 GROUP BY 1,2,3,4 ORDER BY max(a.answered_at) DESC`, owner, source, book)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []wordProgress{}
	for rows.Next() {
		var w wordProgress
		if err := rows.Scan(&w.Source, &w.Book, &w.Unit, &w.Word, &w.Attempts, &w.Correct, &w.Weak); err != nil {
			return nil, err
		}
		result = append(result, w)
	}
	return result, rows.Err()
}

func (s *Store) createWordPractice(ctx context.Context, owner string, in wordInput, b wordBook) (string, error) {
	tx, err := queueTransaction(ctx, s.DB, "vocabulary.create:"+owner)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var id string
	var same bool
	err = tx.QueryRowContext(ctx, "SELECT id,input=$3::jsonb FROM vocabulary_practices WHERE owner_key=$1 AND request_id=$2", owner, in.RequestID, jsonValue(in)).Scan(&id, &same)
	if err == nil {
		if !same {
			return "", generationFailure(409, "The request ID belongs to different vocabulary settings.")
		}
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM vocabulary_practices WHERE owner_key=$1 AND created_at>now()-interval '24 hours'", owner).Scan(&count); err != nil {
		return "", err
	}
	if count >= 20 {
		return "", generationFailure(429, "24 小时内最多新建 20 组词汇练习。 / Up to 20 sets per 24 hours.")
	}
	var progress []wordProgress
	if in.Scope == "weak" {
		progress, err = wordProgressFor(ctx, tx, owner, in.Source, in.Book)
		if err != nil {
			return "", err
		}
	}
	plan, err := planWords(b, in, progress)
	if err != nil {
		return "", err
	}
	id = NewID()
	days := s.RetentionDays
	if days < 1 {
		days = 7
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO vocabulary_practices(id,owner_key,request_id,input,target,remaining,expires_at)
 VALUES($1,$2,$3,$4::jsonb,$5,$6::jsonb,now()+$7*interval '1 day')`, id, owner, in.RequestID, jsonValue(in), len(plan), jsonValue(plan), days)
	if err != nil {
		return "", err
	}
	return id, tx.Commit()
}

func (s *Store) submitWordAnswer(ctx context.Context, p *wordPractice, owner, id, answer string) error {
	i := slices.IndexFunc(p.Questions, func(q wordQuestion) bool { return q.ID == id })
	if i < 0 {
		return aiMissing()
	}
	q := p.Questions[i]
	answer = strings.TrimSpace(answer)
	if q.Target.Mode == "form" {
		if !formAnswer.MatchString(answer) || len(answer) > 80 {
			return generationFailure(400, "请输入一个英文单词。 / Enter one English word.")
		}
	} else if !slices.Contains(q.Options, answer) {
		return generationFailure(400, "请选择一个选项。 / Choose an option.")
	}
	// First submission wins. Returning the existing result also handles a lost
	// network response and concurrent tabs without inflating the statistics.
	var saved string
	err := s.DB.QueryRowContext(ctx, `INSERT INTO vocabulary_answers(session_id,question_id,unit,word,response,correct)
 SELECT id,$2,$3,$4,$5,$6 FROM vocabulary_practices WHERE id=$1 AND owner_key=$7 AND expires_at>now()
 ON CONFLICT(session_id,question_id) DO UPDATE SET response=vocabulary_answers.response RETURNING response`, p.ID, q.ID, q.Target.Unit, q.Target.Word, answer, q.accepts(answer), owner).Scan(&saved)
	if errors.Is(err, sql.ErrNoRows) {
		return aiMissing()
	}
	return err
}

func (s *Store) cleanupVocabulary(ctx context.Context, cutoff time.Time, batch, maxBatches int, dry bool) (int, error) {
	if dry {
		var n int
		err := s.DB.QueryRowContext(ctx, "SELECT count(*) FROM vocabulary_practices WHERE expires_at<=$1 AND remaining IS NOT NULL", cutoff).Scan(&n)
		return n, err
	}
	total := 0
	for range maxBatches {
		r, err := s.DB.ExecContext(ctx, `WITH purged AS (
   UPDATE vocabulary_practices SET questions='[]',remaining=NULL WHERE id IN (
    SELECT id FROM vocabulary_practices WHERE expires_at<=$1 AND remaining IS NOT NULL ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED
   ) RETURNING id
  ), erased AS (UPDATE vocabulary_answers SET response='' WHERE session_id IN (SELECT id FROM purged))
  SELECT id FROM purged`, cutoff, batch)
		if err != nil {
			return total, err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return total, err
		}
		total += int(n)
		if n < int64(batch) {
			break
		}
	}
	return total, nil
}
