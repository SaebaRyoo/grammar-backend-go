package grammar

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Existing generation fixtures describe grammar answers. Supply a separate,
// explicit passing review while keeping their generation-call counters scoped.
// Review failure and repair scenarios use their own servers below.
func aiTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var body struct {
			Messages []struct{ Content string }
		}
		_ = json.Unmarshal(raw, &body)
		if len(body.Messages) == 2 && body.Messages[0].Content == structureRepairPrompt {
			var data struct{ StructureRepairs []structureRepair }
			if err := json.Unmarshal([]byte(body.Messages[1].Content), &data); err != nil {
				t.Error(err)
				return
			}
			var reports []questionReview
			for _, item := range data.StructureRepairs {
				reports = append(reports, questionReview{Index: answerIndex(item.Index), Structure: fixtureStructure(item.Sentence)})
			}
			writeReviewAI(t, w, reports)
			return
		}
		if len(body.Messages) == 2 && body.Messages[0].Content == questionReviewPrompt {
			var data struct {
				Questions      []reviewQuestion
				StructureGuide string
			}
			if err := json.Unmarshal([]byte(body.Messages[1].Content), &data); err != nil {
				t.Error(err)
				return
			}
			reviews := make([]questionReview, 0, len(data.Questions))
			for _, question := range data.Questions {
				review := reviewFixture(question.Index, 0)
				if data.StructureGuide != "" {
					t.Error("content reviewer received annotation instructions")
				}
				reviews = append(reviews, review)
			}
			writeReviewAI(t, w, reviews)
			return
		}
		handler.ServeHTTP(w, r)
	}))
}

func boolPointer(value bool) *bool { return &value }

func writeReviewAI(t *testing.T, w http.ResponseWriter, reviews []questionReview) {
	t.Helper()
	content, err := json.Marshal(map[string]any{"reviews": reviews})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(content)}}},
		"usage":   map[string]int{"prompt_tokens": 100, "completion_tokens": 10},
	})
}

type draftRequest struct {
	Scenario                string
	ScenarioPlan            []draftAssignment
	Lessons                 []generationRule
	PreviousExamplesToAvoid []string
	RejectedQuestions       []rejectedQuestion
}

func readDraft(t *testing.T, r *http.Request) draftRequest {
	t.Helper()
	var body struct{ Messages []struct{ Content string } }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
		t.Errorf("bad generation payload: %v", err)
		return draftRequest{ScenarioPlan: []draftAssignment{{}}}
	}
	return parseDraft(t, body.Messages[1].Content)
}

func parseDraft(t *testing.T, text string) draftRequest {
	t.Helper()
	var d draftRequest
	if err := json.Unmarshal([]byte(text), &d); err != nil || len(d.ScenarioPlan) == 0 || len(d.ScenarioPlan) > 3 || len(d.PreviousExamplesToAvoid) > 4 {
		t.Errorf("invalid draft group: %v", err)
		return draftRequest{ScenarioPlan: []draftAssignment{{}}}
	}
	sections := map[string]int{}
	for _, lesson := range d.Lessons {
		for _, section := range lesson.Sections {
			if _, exists := sections[section.SectionID]; exists {
				t.Errorf("duplicated section %s", section.SectionID)
			}
			sections[section.SectionID] = lesson.RuleID
		}
	}
	seen := map[int]bool{}
	for _, a := range d.ScenarioPlan {
		if seen[a.QuestionIndex] || a.RuleID == 0 || sections[a.SectionID] != a.RuleID {
			t.Errorf("missing lesson or duplicate assignment %+v", a)
		}
		seen[a.QuestionIndex] = true
	}
	return d
}

func (d draftRequest) fixture() []wireQuestion {
	var questions []wireQuestion
	for _, a := range d.ScenarioPlan {
		i := a.QuestionIndex
		questions = append(questions, generationFixtureQuestions(i, i+1)[0])
	}
	return questions
}

func draftFixture(t *testing.T, r *http.Request) []wireQuestion {
	t.Helper()
	return readDraft(t, r).fixture()
}
