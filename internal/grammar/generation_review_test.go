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

func reviewFixture(index int, valid ...int) questionReview {
	report := questionReview{Index: answerIndex(index), ExplanationConsistent: boolPointer(true), LessonMatches: boolPointer(true)}
	for option := 0; option < 4; option++ {
		verdict := "invalid"
		for _, accepted := range valid {
			if option == accepted {
				verdict = "valid"
			}
		}
		report.Verdicts = append(report.Verdicts, verdict)
	}
	return report
}

func TestContentReviewDetectsWrongAnswersAmbiguityAndFalseExplanation(t *testing.T) {
	questions := []Exercise{
		{Sentence: "The handler referred to paragraph ___ of the policy.", Options: []string{"two", "second", "the second", "secondly"}, Answer: 1},
		{Sentence: "The buyer wishes the bike ___ a brighter colour.", Options: []string{"is", "was", "were", "had been"}, Answer: 2},
		{Sentence: "The guests ___ at noon.", Options: []string{"arrived", "arriving", "arrival", "arrives"}, Answer: 0},
	}
	reports := []questionReview{reviewFixture(0, 0), reviewFixture(1, 1, 2), reviewFixture(2, 0)}
	reports[0].ExplanationConsistent = boolPointer(false)
	reports[0].Feedback = "The ordinal must precede the noun. The explanation invents an article before the blank."
	for i, q := range questions {
		reason, err := reports[i].validate(q, i)
		if err != nil || (reason != "") != (i < 2) {
			t.Fatalf("unexpected review for question %d: %s %v", i, reason, err)
		}
	}
	options := reviewInput(questions[0], 0).Options
	payload, _ := json.Marshal(reviewInput(questions[0], 0))
	if strings.Contains(string(payload), "authorAnswer") || strings.Contains(string(payload), "\"answer\"") {
		t.Fatal("reviewer received the author's answer key")
	}
	if options[0].Sentence != "The handler referred to paragraph two of the policy." ||
		options[1].Sentence != "The handler referred to paragraph second of the policy." {
		t.Fatal("review did not receive the actual completed alternatives", options)
	}
	// Correct indexing alone cannot make a false explanation acceptable.
	questions[0].Answer = 0
	reason, err := reports[0].validate(questions[0], 0)
	if err != nil || reason == "" {
		t.Fatal("inconsistent explanation passed", reason, err)
	}
}

func TestContentReviewRequiresCompleteUnambiguousReports(t *testing.T) {
	q := Exercise{Answer: 0, Options: []string{"arrived", "arriving", "arrival", "arrives"}}
	for _, change := range []func(*questionReview){
		func(r *questionReview) { r.Index = nil },
		func(r *questionReview) { r.Index = answerIndex(9) },
		func(r *questionReview) { r.ExplanationConsistent = nil },
		func(r *questionReview) { r.LessonMatches = nil },
		func(r *questionReview) { r.Verdicts = r.Verdicts[:3] },
		func(r *questionReview) { r.Verdicts = append(r.Verdicts, "invalid") },
		func(r *questionReview) { r.Verdicts[0] = "probably" },
		func(r *questionReview) { r.Verdicts[0] = "" },
	} {
		report := reviewFixture(0, 0)
		change(&report)
		if _, err := report.validate(q, 0); err == nil {
			t.Fatal("incomplete review was accepted", report)
		}
	}
	report := reviewFixture(0, 0)
	report.Verdicts[1] = "uncertain"
	reason, err := report.validate(q, 0)
	if err != nil || reason == "" {
		t.Fatal("uncertain alternative was accepted", reason, err)
	}
}

func TestGenerationReviewsAndRepairsOnlyRejectedQuestions(t *testing.T) {
	var drafts, reviews [3]atomic.Int32
	original := generationFixtureQuestions(0, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Messages[0].Content == questionReviewPrompt {
			var data struct{ Questions []reviewQuestion }
			_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
			var reports []questionReview
			for _, q := range data.Questions {
				i := q.Index
				pass := reviews[i].Add(1)
				if i == 1 && pass == 1 && q.Options[0].Sentence != completedExample(Exercise{Sentence: original[i].Sentence, Options: original[i].Options, Answer: 0}) {
					t.Error("review skipped completed alternatives")
				}
				verdict := reviewFixture(i, 0)
				if i == 1 && pass < 3 {
					verdict = reviewFixture(i, 0, 1)
				}
				reports = append(reports, verdict)
			}
			slices.Reverse(reports)
			writeReviewAI(t, w, reports)
			return
		}
		d := parseDraft(t, body.Messages[1].Content)
		questions := d.fixture()
		for j, q := range questions {
			i := *q.QuestionIndex
			attempt := drafts[i].Add(1)
			if attempt > 1 {
				if i != 1 || len(questions) != 1 || len(d.RejectedQuestions) != 1 || d.RejectedQuestions[0].Index != 1 || !strings.Contains(d.RejectedQuestions[0].Feedback, "valid option indices [0 1]") {
					t.Errorf("repair lost its target or feedback: %+v", d)
				}
				source := int(attempt) + 1
				questions[j] = generationFixtureQuestions(source, source+1)[0]
				questions[j].QuestionIndex = answerIndex(i)
			}
		}
		slices.Reverse(questions)
		writeAI(t, w, questions)
	}))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
	qs, err := g.GenerateInitial(context.Background(), generationFixtureInput())
	if err != nil || len(qs) != 3 {
		t.Fatalf("failed repair: %v, %v", qs, err)
	}
	for i, want := range []int32{1, 3, 1} {
		if drafts[i].Load() != want || reviews[i].Load() != want {
			t.Errorf("unexpected requests for %d: %d drafts %d reviews", i, drafts[i].Load(), reviews[i].Load())
		}
	}
	if qs[0].Sentence != original[0].Sentence || qs[2].Sentence != original[2].Sentence || qs[1].Sentence != generationFixtureQuestions(4, 5)[0].Sentence {
		t.Fatal("rejected draft survived or response order changed")
	}
}

func TestUnavailableReviewDoesNotPublishOrRegenerateUncheckedQuestions(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		var drafts, reviews atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Messages []struct{ Content string } }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Messages[0].Content != questionReviewPrompt {
				drafts.Add(1)
				writeAI(t, w, parseDraft(t, body.Messages[1].Content).fixture())
				return
			}
			reviews.Add(1)
			if malformed {
				writeAI(t, w, nil)
				return
			}
			var data struct{ Questions []reviewQuestion }
			_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
			var reports []questionReview
			for _, q := range data.Questions {
				reports = append(reports, reviewFixture(q.Index, 0, 1))
			}
			writeReviewAI(t, w, reports)
		}))
		g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
		questions, err := g.GenerateInitial(context.Background(), generationFixtureInput())
		server.Close()
		if err == nil || len(questions) != 0 {
			t.Fatal("unchecked questions were published", questions)
		}
		if malformed && (drafts.Load() != 1 || reviews.Load() != 2) {
			t.Fatal("review failure regenerated the draft", drafts.Load(), reviews.Load())
		}
		if !malformed && (drafts.Load() != maxQuestionAttempts || reviews.Load() != drafts.Load()) {
			t.Fatal("repeated review rejection was bypassed", drafts.Load(), reviews.Load())
		}
	}
}

func TestReviewAndRepairPreserveQuestionIndicesAndAssignments(t *testing.T) {
	job := questionJob{scene: plannedScenario{QuestionIndex: 1}, lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}}
	for _, change := range []func(*wireQuestion){
		func(q *wireQuestion) { q.QuestionIndex = nil },
		func(q *wireQuestion) { q.QuestionIndex = answerIndex(0) },
		func(q *wireQuestion) { q.RuleID = 3 },
		func(q *wireQuestion) { q.SectionID = "2-2" },
	} {
		q := generationFixtureQuestions(1, 2)[0]
		change(&q)
		if _, err := job.validate(q); err == nil {
			t.Fatal("repair changed an accepted slot or assignment", q)
		}
	}
	q := Exercise{Sentence: "Choose the correct sentence.", Options: []string{"They work.", "They works.", "They working.", "They working now."}, Answer: 0}
	if reviewInput(q, 0).Options[1].Sentence != q.Options[1] {
		t.Fatal("sentence-selection review rewrote an option")
	}
	if !strings.Contains(questionReviewPrompt, "accepted alternative") {
		t.Fatal("review prompt omitted alternative valid forms")
	}
}
