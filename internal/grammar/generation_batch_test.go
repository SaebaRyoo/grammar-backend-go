package grammar

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestQuestionGroupsShareOnlyAssignedLessons(t *testing.T) {
	var drafts, reviews [4]atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
			t.Error("invalid model request")
			return
		}
		data := body.Messages[1].Content
		if strings.Count(data, "Use the present simple for routines.") != 1 || strings.Count(data, "Use third person singular.") != 1 || strings.Contains(data, "Unused lesson") {
			t.Error("sections missing or repeated")
		}
		if body.Messages[0].Content == questionReviewPrompt {
			if strings.Contains(data, `"answer"`) || strings.Contains(data, "structureGuide") {
				t.Error("unexpected answer key or structure payload")
			}
			var payload struct{ Questions []reviewQuestion }
			if err := json.Unmarshal([]byte(data), &payload); err != nil {
				t.Error(err)
				return
			}
			reviews[len(payload.Questions)].Add(1)
			var reports []questionReview
			for _, q := range payload.Questions {
				if q.Options[2].Sentence != generationExamples()[q.Index] {
					t.Error("completed options out of order")
				}
				reports = append(reports, reviewFixture(q.Index, 2))
			}
			writeReviewAI(t, w, reports)
			return
		}
		d := parseDraft(t, data)
		qs := d.fixture()
		drafts[len(qs)].Add(1)
		for j, a := range d.ScenarioPlan {
			want := []string{"2-1", "2-2"}[a.QuestionIndex%2]
			if a.SectionID != want {
				t.Errorf("wrong section for %d", a.QuestionIndex)
			}
			qs[j].SectionID = a.SectionID
			qs[j].Options[2], qs[j].Options[0] = qs[j].Options[0], qs[j].Options[2]
			qs[j].Answer = answerIndex(2)
		}
		writeAI(t, w, qs)
	}))
	defer server.Close()
	content := generationFixtureContent()
	content.Rules[0].Sections = append(content.Rules[0].Sections, Section{ID: "2-2", Text: "Use third person singular."}, Section{ID: "2-3", Text: "Unused lesson"})
	input := generationFixtureInput()
	input.Count = 5
	input.SectionIDs = append(input.SectionIDs, "2-2")
	g := Generator{Content: content, Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
	qs, err := g.GenerateInitial(context.Background(), input)
	if err != nil || len(qs) != 5 {
		t.Fatalf("delivered %d: %v", len(qs), err)
	}
	for i, q := range qs {
		if completedExample(q) != generationExamples()[i] || q.Structure == nil {
			t.Errorf("lost answer or annotation at %d", i)
		}
	}
	for n, want := range []int32{0, 0, 1, 1} {
		if drafts[n].Load() != want || reviews[n].Load() != want {
			t.Errorf("group of %d had %d drafts, %d reviews", n, drafts[n].Load(), reviews[n].Load())
		}
	}
}

func TestInvalidReviewEntriesRetryOnlyTheirOriginalDraft(t *testing.T) {
	for _, problem := range []string{"missing", "duplicate", "wrong type", "missing index"} {
		t.Run(problem, func(t *testing.T) {
			var drafts, reviews atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Messages []struct{ Content string } }
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body.Messages[0].Content != questionReviewPrompt {
					drafts.Add(1)
					writeAI(t, w, parseDraft(t, body.Messages[1].Content).fixture())
					return
				}
				var data struct{ Questions []reviewQuestion }
				_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
				if reviews.Add(1) == 1 {
					reports := []any{reviewFixture(2, 0), reviewFixture(0, 0), reviewFixture(99, 0)}
					switch problem {
					case "duplicate":
						reports = append(reports, reviewFixture(1, 0), reviewFixture(1, 1))
					case "wrong type":
						reports = append(reports, map[string]any{"questionIndex": 1, "verdicts": 42})
					case "missing index":
						report := reviewFixture(1, 0)
						report.Index = nil
						reports = append(reports, report)
					}
					raw, _ := json.Marshal(map[string]any{"reviews": reports})
					_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": string(raw)}}}})
					return
				}
				if len(data.Questions) != 1 || data.Questions[0].Index != 1 || data.Questions[0].ResponseCorrection == "" {
					t.Error("unexpected review retry")
				}
				writeReviewAI(t, w, []questionReview{reviewFixture(1, 0)})
			}))
			defer server.Close()
			g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
			qs, err := g.GenerateInitial(context.Background(), generationFixtureInput())
			if err != nil || len(qs) != 3 || drafts.Load() != 1 || reviews.Load() != 2 {
				t.Fatalf("got %d exercises in %d drafts and %d reviews: %v", len(qs), drafts.Load(), reviews.Load(), err)
			}
		})
	}
}

func TestTruncatedGroupSplitsOnlyTheAffectedStage(t *testing.T) {
	for _, stage := range []string{"generation", "review"} {
		t.Run(stage, func(t *testing.T) {
			var drafts, reviews atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Messages []struct{ Content string } }
				_ = json.NewDecoder(r.Body).Decode(&body)
				truncated := func() { _, _ = w.Write([]byte(`{"choices":[{"finish_reason":"length","message":{"content":"{"}}]}`)) }
				if body.Messages[0].Content != questionReviewPrompt {
					d := parseDraft(t, body.Messages[1].Content)
					n := drafts.Add(1)
					if stage == "generation" && n == 1 {
						truncated()
						return
					}
					if stage == "generation" && len(d.ScenarioPlan) != 1 {
						t.Error("truncated draft group was not split")
					}
					writeAI(t, w, d.fixture())
					return
				}
				var data struct{ Questions []reviewQuestion }
				_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
				n := reviews.Add(1)
				if stage == "review" && n == 1 {
					truncated()
					return
				}
				if len(data.Questions) != 1 {
					t.Error("expected a single question after truncation")
					return
				}
				writeReviewAI(t, w, []questionReview{reviewFixture(data.Questions[0].Index, 0)})
			}))
			defer server.Close()
			g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
			qs, err := g.GenerateInitial(context.Background(), generationFixtureInput())
			wantDrafts, wantReviews := int32(4), int32(3)
			if stage == "review" {
				wantDrafts, wantReviews = 1, 4
			}
			if err != nil || len(qs) != 3 || drafts.Load() != wantDrafts || reviews.Load() != wantReviews {
				t.Fatalf("got %d exercises in %d drafts and %d reviews: %v", len(qs), drafts.Load(), reviews.Load(), err)
			}
		})
	}
}

func TestPromptHistoryLimitPreservesWholeSessionDeduplication(t *testing.T) {
	set := newQuestionSet(nil)
	var first Exercise
	for i, raw := range generationFixtureQuestions(0, 7) {
		q := Exercise{Sentence: raw.Sentence, Options: raw.Options, Answer: *raw.Answer}
		if i == 0 {
			first = q
		}
		set.add(q)
	}
	if !slices.Equal(set.examplesToAvoid(), generationExamples()[3:]) {
		t.Error("prompt history is not limited to the latest four examples")
	}
	if set.distinct(first, false) {
		t.Error("older stem was forgotten")
	}
	// Check fingerprints too, using a different blank for the same sentence.
	first.Sentence = "Guild leaders ___ resources before every raid."
	first.Options[0] = "share"
	if set.distinct(first, true) {
		t.Error("older completed sentence was forgotten")
	}
}
