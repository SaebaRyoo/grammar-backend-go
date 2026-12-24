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
				review := questionReview{Index: answerIndex(question.Index), ExplanationConsistent: boolPointer(true), LessonMatches: boolPointer(true)}
				if data.StructureGuide != "" {
					review.Structure = fixtureStructure(question.Question)
				}
				for index := range question.Options {
					verdict := "invalid"
					if index == 0 {
						verdict = "valid"
					}
					review.Options = append(review.Options, reviewVerdict{Index: answerIndex(index), Verdict: verdict, Reason: "Fixture verdict for this option."})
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
	ScenarioPlan            []plannedScenario
	Lessons                 []generationRule
	QuestionAllocation      []RuleAllocation
	PreviousExamplesToAvoid []string
	RejectedQuestions       []rejectedQuestion
	ValidationReminder      string
}

func readDraft(t *testing.T, r *http.Request) draftRequest {
	t.Helper()
	var body struct{ Messages []struct{ Content string } }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
		t.Errorf("bad generation payload: %v", err)
		return draftRequest{ScenarioPlan: []plannedScenario{{}}}
	}
	return parseDraft(t, body.Messages[1].Content)
}

func parseDraft(t *testing.T, text string) draftRequest {
	t.Helper()
	var d draftRequest
	if err := json.Unmarshal([]byte(text), &d); err != nil || len(d.ScenarioPlan) != 1 || len(d.Lessons) != 1 || len(d.Lessons[0].Sections) != 1 || len(d.QuestionAllocation) != 1 || d.QuestionAllocation[0].Count != 1 {
		t.Errorf("expected a single assigned slot: %v", err)
		return draftRequest{ScenarioPlan: []plannedScenario{{}}}
	}
	return d
}
func (d draftRequest) index() int { return d.ScenarioPlan[0].QuestionIndex }

func draftFixture(t *testing.T, r *http.Request) []wireQuestion {
	t.Helper()
	index := readDraft(t, r).index()
	return generationFixtureQuestions(index, index+1)
}
