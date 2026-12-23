package grammar

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func reviewFixture(index int, valid ...int) questionReview {
	report := questionReview{Index: answerIndex(index), Checks: map[string]string{}, StructureAction: "keep"}
	for key := range questionRubric {
		report.Checks[key] = "pass"
	}
	for option := 0; option < 4; option++ {
		verdict := "invalid"
		for _, accepted := range valid {
			if option == accepted {
				verdict = "valid"
			}
		}
		report.Options = append(report.Options, reviewVerdict{Index: answerIndex(option), Verdict: verdict, Reason: "Specific fixture assessment."})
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
	reports[0].Checks["explanation"] = "fail"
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
	q := Exercise{Answer: 0}
	for _, change := range []func(*questionReview){
		func(r *questionReview) { r.Index = nil },
		func(r *questionReview) { r.Index = answerIndex(9) },
		func(r *questionReview) { delete(r.Checks, "explanation") },
		func(r *questionReview) { delete(r.Checks, "lesson") },
		func(r *questionReview) { r.Checks["format"] = "probably" },
		func(r *questionReview) { r.Checks["extra"] = "pass" },
		func(r *questionReview) { r.Options = r.Options[:3] },
		func(r *questionReview) { r.Options[3].Index = answerIndex(0) },
		func(r *questionReview) { r.Options[0].Verdict = "probably" },
		func(r *questionReview) { r.Options[0].Reason = "" },
	} {
		report := reviewFixture(0, 0)
		change(&report)
		if _, err := report.validate(q, 0); err == nil {
			t.Fatal("incomplete review was accepted", report)
		}
	}
	report := reviewFixture(0, 0)
	report.Options[1].Verdict = "uncertain"
	reason, err := report.validate(q, 0)
	if err != nil || reason == "" {
		t.Fatal("uncertain alternative was accepted", reason, err)
	}
}

func TestReviewRequiresAnExplicitPassForEveryCriterion(t *testing.T) {
	for _, key := range []string{"format", "lesson", "scene", "context", "explanation", "diversity"} {
		if questionRubric[key] == "" {
			t.Errorf("missing criterion %s", key)
		}
	}
	for key := range questionRubric {
		for _, status := range []string{"fail", "uncertain"} {
			report := reviewFixture(0, 0)
			report.Checks[key] = status
			reason, err := report.validate(Exercise{Answer: 0}, 0)
			if err != nil || !strings.Contains(reason, key+"="+status) {
				t.Fatalf("missing rewrite feedback for %s=%s: %s %v", key, status, reason, err)
			}
		}
		report := reviewFixture(0, 0)
		delete(report.Checks, key)
		if _, err := report.validate(Exercise{Answer: 0}, 0); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("missing review check %s did not trigger a response correction: %v", key, err)
		}
	}
}

func TestSentenceChoiceUsesRubricAndRetriesOnlyIncompleteReview(t *testing.T) {
	var drafts, reviews atomic.Int32
	job := questionJob{
		lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}},
		scene:  plannedScenario{QuestionIndex: 4, Scene: "custom"}, label: "Daily routines at work",
	}
	choice := sentenceSelectionFixture()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		_ = json.NewDecoder(r.Body).Decode(&body)
		var data struct {
			Rubric                       map[string]string
			Scenario, ResponseCorrection string
			Questions                    []reviewQuestion
			RejectedQuestions            []rejectedQuestion
		}
		if err := json.Unmarshal([]byte(body.Messages[1].Content), &data); err != nil ||
			!maps.Equal(data.Rubric, questionRubric) || data.Scenario != "custom: "+job.label {
			t.Error("writer and reviewer must receive the same scenario and rubric", err)
		}
		if body.Messages[0].Content != questionReviewPrompt {
			q := generationFixtureQuestions(0, 1)[0]
			q.Options, q.Structure = choice.Options, choice.Structure
			q.Sentence = "I know which sentence is correct."
			if drafts.Add(1) > 1 {
				if len(data.RejectedQuestions) != 1 || !strings.Contains(data.RejectedQuestions[0].Feedback, "format=fail") {
					t.Errorf("missing format feedback: %+v", data.RejectedQuestions)
				}
				q.Sentence = "Pick the best sentence."
			}
			writeAI(t, w, []wireQuestion{q})
			return
		}
		q := data.Questions[0]
		if q.Structure == nil || len(q.Structure.Options) != 4 {
			t.Error("reviewer did not receive the original choice annotations")
		}
		report := reviewFixture(q.Index, 0)
		switch reviews.Add(1) {
		case 1:
			delete(report.Checks, "format")
		case 2:
			if !strings.Contains(data.ResponseCorrection, "format") || q.Question != "I know which sentence is correct." {
				t.Error("the incomplete review should be retried on the same draft")
			}
			report.Checks["format"] = "fail"
			report.Feedback = "Ask the learner to select a sentence."
		case 3:
			if data.ResponseCorrection != "" || q.Question != "Pick the best sentence." {
				t.Error("wrong rewrite or stale response correction")
			}
		}
		writeReviewAI(t, w, []questionReview{report})
	}))
	defer model.Close()
	g := Generator{Client: model.Client()}
	set := newQuestionSet(nil)
	q, err := g.generateQuestion(context.Background(), modelEndpoint{base: model.URL}, job, set)
	if err != nil || drafts.Load() != 2 || reviews.Load() != 3 || q.Sentence != "Pick the best sentence." ||
		completedExample(q) != "They work." || validateSentenceStructure(q) != nil ||
		!slices.Equal(set.examplesToAvoid(), []string{"They work."}) || len(set.pending) != 0 {
		t.Fatalf("wrong acceptance or retry: %+v %v drafts=%d reviews=%d", q, err, drafts.Load(), reviews.Load())
	}
}

func TestExerciseDiversityRejectsNameSwapsThroughReview(t *testing.T) {
	previous := []Exercise{{Sentence: "The player named Alex ___ every evening.", Options: []string{"plays"}}}
	for _, example := range generationExamples() {
		previous = append(previous, Exercise{Sentence: "Pick a sentence.", Options: []string{example}})
	}
	set := newQuestionSet(previous)
	var drafts, reviews atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Messages[0].Content == questionReviewPrompt {
			var data struct{ ComparisonExamples []string }
			_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
			if !slices.Contains(data.ComparisonExamples, completedExample(previous[0])) || len(data.ComparisonExamples) >= len(previous) {
				t.Errorf("expected the closest earlier example in a limited comparison: %v", data.ComparisonExamples)
			}
			report := reviewFixture(0, 0)
			if reviews.Add(1) == 1 {
				report.Checks["diversity"] = "fail"
				report.Feedback = "Only the player's name changed."
			}
			writeReviewAI(t, w, []questionReview{report})
			return
		}
		q := generationFixtureQuestions(0, 1)[0]
		q.Sentence, q.Options[0] = "The player named Jamie ___ every evening.", "plays"
		if drafts.Add(1) > 1 {
			d := parseDraft(t, body.Messages[1].Content)
			if len(d.RejectedQuestions) != 1 || !strings.Contains(d.RejectedQuestions[0].Feedback, "diversity=fail") {
				t.Error("similarity alone rejected the question before review")
			}
			q.Sentence, q.Options[0] = "The player named Jamie ___ every morning.", "coaches"
		}
		writeAI(t, w, []wireQuestion{q})
	}))
	defer model.Close()
	job := questionJob{lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}}
	g := Generator{Client: model.Client()}
	q, err := g.generateQuestion(context.Background(), modelEndpoint{base: model.URL}, job, set)
	if err != nil || drafts.Load() != 2 || reviews.Load() != 2 || completedExample(q) != "The player named Jamie coaches every morning." {
		t.Fatalf("wrong decision for a similar sentence: %v %v", q, err)
	}
}

func TestGenerationReviewsAndRepairsOnlyRejectedQuestions(t *testing.T) {
	var drafts, reviews [3]atomic.Int32
	// Do not release draft 0 until slot 1 has been reviewed, rejected twice,
	// rewritten and reviewed again. A batch barrier here would deadlock.
	approved := make(chan struct{})
	original := generationFixtureQuestions(0, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Messages[0].Content == questionReviewPrompt {
			var data struct{ Questions []reviewQuestion }
			_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
			if len(data.Questions) != 1 {
				t.Error("review request should contain one draft")
				return
			}
			q := data.Questions[0]
			i := q.Index
			pass := reviews[i].Add(1)
			if i == 1 && pass == 1 && q.Options[0].Sentence != completedExample(Exercise{Sentence: original[i].Sentence, Options: original[i].Options, Answer: 0}) {
				t.Error("review skipped completed alternatives")
			}
			if i == 1 && pass < 3 {
				writeReviewAI(t, w, []questionReview{reviewFixture(i, 0, 1)})
				return
			}
			if i == 1 && pass == 3 {
				close(approved)
			}
			writeReviewAI(t, w, []questionReview{reviewFixture(i, 0)})
			return
		}
		d := parseDraft(t, body.Messages[1].Content)
		i := d.index()
		attempt := drafts[i].Add(1)
		if i == 0 {
			select {
			case <-approved:
			case <-time.After(4 * time.Second):
				t.Error("another draft blocked review and retry")
			}
		}
		source := i
		if attempt > 1 {
			if i != 1 || len(d.RejectedQuestions) != 1 || d.RejectedQuestions[0].Index != 1 || !strings.Contains(d.RejectedQuestions[0].Feedback, "valid option indices [0 1]") {
				t.Errorf("repair lost its target or feedback: %+v", d)
			}
			source = int(attempt) + 1
		}
		draft := generationFixtureQuestions(source, source+1)
		draft[0].QuestionIndex = answerIndex(i)
		writeAI(t, w, draft)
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
				i := parseDraft(t, body.Messages[1].Content).index()
				writeAI(t, w, generationFixtureQuestions(i, i+1))
				return
			}
			reviews.Add(1)
			if malformed {
				writeAI(t, w, nil)
				return
			}
			var data struct{ Questions []reviewQuestion }
			_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
			writeReviewAI(t, w, []questionReview{reviewFixture(data.Questions[0].Index, 0, 1)})
		}))
		g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
		questions, err := g.GenerateInitial(context.Background(), generationFixtureInput())
		server.Close()
		if err == nil || len(questions) != 0 {
			t.Fatal("unchecked questions were published", questions)
		}
		if malformed && (drafts.Load() != 3 || reviews.Load() != 6) {
			t.Fatal("review failure regenerated the draft", drafts.Load(), reviews.Load())
		}
		if !malformed && (drafts.Load() != 3*maxQuestionAttempts || reviews.Load() != drafts.Load()) {
			t.Fatal("repeated review rejection was bypassed", drafts.Load(), reviews.Load())
		}
	}
}

func TestReviewAndRepairPreserveQuestionIndicesAndAssignments(t *testing.T) {
	job := questionJob{scene: plannedScenario{QuestionIndex: 1}, lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}}
	for _, change := range []func(*wireQuestion){
		func(q *wireQuestion) { q.QuestionIndex = answerIndex(0) },
		func(q *wireQuestion) { q.RuleID = 3 },
		func(q *wireQuestion) { q.SectionID = "2-2" },
	} {
		q := generationFixtureQuestions(0, 1)[0]
		change(&q)
		if _, err := job.validate(q, nil); err == nil {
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
