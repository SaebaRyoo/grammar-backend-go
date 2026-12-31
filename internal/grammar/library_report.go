package grammar

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"html/template"
	"io"
	"slices"
	"strings"
	"time"
)

type coverageCount struct {
	Total, Used, Answered, Ready, Assigned int
}

type termSource struct {
	Book, Scene string
	Unit        int
}

type termUsage struct {
	Word                       string
	Sources                    []termSource
	Questions, Answered, Ready int
	Assigned                   bool
}

// Count a catalog term once per exercise, even if it occurs repeatedly or
// appears in multiple volumes. A phrase can also contain other indexed terms.
type vocabularyIndex struct {
	words     map[string]*termUsage
	byText    map[string][]*termUsage
	maxLength int
}

func indexTargets(catalog vocabularyCatalog) *vocabularyIndex {
	v := &vocabularyIndex{words: map[string]*termUsage{}, byText: map[string][]*termUsage{}}
	for scene, books := range catalog {
		for book, units := range books {
			for _, u := range units {
				for _, word := range u.Words {
					key := strings.ToLower(word)
					term := v.words[key]
					if term == nil {
						term = &termUsage{Word: word}
						v.words[key] = term
						normalized := strings.TrimSpace(lexicalText(word))
						v.byText[normalized] = append(v.byText[normalized], term)
						v.maxLength = max(v.maxLength, len(strings.Fields(normalized)))
					}
					term.Sources = append(term.Sources, termSource{book, scene, u.Unit})
				}
			}
		}
	}
	return v
}

func (v *vocabularyIndex) count(q Exercise, delivered, answered int, ready bool) {
	words := strings.Fields(lexicalText(completedExample(q)))
	seen := map[*termUsage]bool{}
	for i := range words {
		for j := i + 1; j <= min(i+v.maxLength, len(words)); j++ {
			for _, term := range v.byText[strings.Join(words[i:j], " ")] {
				if seen[term] {
					continue
				}
				seen[term] = true
				term.Questions += delivered
				term.Answered += answered
				if ready {
					term.Ready++
				}
			}
		}
	}
}

func (c *coverageCount) include(term *termUsage) {
	c.Total++
	if term.Questions > 0 {
		c.Used++
	}
	if term.Answered > 0 {
		c.Answered++
	}
	if term.Ready > 0 {
		c.Ready++
	}
	if term.Assigned {
		c.Assigned++
	}
}

type libraryReport struct {
	AsOf                                               string
	Generated, Reused, Answered, Entries, Ready, Plans int
	Statuses                                           map[string]int
	All, Thematic                                      coverageCount
	Books                                              map[string]*coverageCount
	Scenes                                             map[string]string
	Words                                              []*termUsage `json:",omitempty"`
}

func (r *libraryReport) summarize(v *vocabularyIndex) {
	r.Books = map[string]*coverageCount{}
	r.Scenes = map[string]string{"shared": "通用"}
	for _, scene := range vocabularyScenes {
		r.Scenes[scene.ID] = scene.Zh
	}
	for _, term := range v.words {
		r.All.include(term)
		thematic := false
		books := map[string]bool{}
		for _, src := range term.Sources {
			if src.Scene != "shared" {
				thematic = true
			}
			if books[src.Book] {
				continue
			}
			books[src.Book] = true
			if r.Books[src.Book] == nil {
				r.Books[src.Book] = &coverageCount{}
			}
			r.Books[src.Book].include(term)
		}
		if thematic {
			r.Thematic.include(term)
		}
		slices.SortFunc(term.Sources, func(a, b termSource) int {
			if a.Book == b.Book {
				return a.Unit - b.Unit
			}
			return strings.Compare(a.Book, b.Book)
		})
		r.Words = append(r.Words, term)
	}
	slices.SortFunc(r.Words, func(a, b *termUsage) int { return strings.Compare(strings.ToLower(a.Word), strings.ToLower(b.Word)) })
}

// Only anonymous term counts and course metadata leave this function.
func (s *Store) LibraryStats(ctx context.Context, root string, html bool, out io.Writer) error {
	catalog, err := loadVocabulary(root)
	if err != nil {
		return err
	}
	v := indexTargets(catalog)
	r := libraryReport{Statuses: map[string]int{}, AsOf: time.Now().Format("2006-01-02 15:04 MST")}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT l.sentence,l.options,l.answer,l.status,
		count(u.question_id) FILTER (WHERE u.source<>'reused'),count(u.question_id) FILTER (WHERE u.source='reused'),count(a.question_id)
		FROM question_library l LEFT JOIN question_library_uses u ON u.library_id=l.id
		LEFT JOIN training_attempts a ON a.session_id=u.session_id AND a.question_id=u.question_id
		GROUP BY l.id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var q Exercise
		var status string
		var generated, reused, answered int
		if err := rows.Scan(&q.Sentence, newJSONScan(&q.Options), &q.Answer, &status, &generated, &reused, &answered); err != nil {
			rows.Close()
			return err
		}
		r.Statuses[status]++
		r.Entries++
		r.Generated += generated
		r.Reused += reused
		r.Answered += answered
		if q.Answer >= 0 && q.Answer < len(q.Options) {
			v.count(q, generated+reused, answered, status == "ready")
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	r.Ready = r.Statuses["ready"]
	rows, err = tx.QueryContext(ctx, `SELECT generation_plan->'vocabulary' FROM training_sessions
		WHERE provider IN ('deepseek','openai') AND scene<>'custom' AND NOT ('custom'=ANY(scenes))
		AND custom_scene='' AND jsonb_typeof(generation_plan->'vocabulary')='array'`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var units []VocabularyUnit
		if err := rows.Scan(newJSONScan(&units)); err != nil {
			rows.Close()
			return err
		}
		r.Plans++
		for _, unit := range units {
			for _, w := range unit.Words {
				if term := v.words[strings.ToLower(w)]; term != nil {
					term.Assigned = true
				}
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.summarize(v)
	if html {
		page, err := template.New("coverage").Parse(coveragePage)
		if err != nil {
			return err
		}
		return page.Execute(out, &r)
	}
	r.Words = nil
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

//go:embed library_report.html
var coveragePage string
