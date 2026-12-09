package grammar

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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
		report.Options = append(report.Options, reviewVerdict{Index: answerIndex(option), Verdict: verdict, Reason: "Specific fixture assessment."})
	}
	return report
}

func reviewJSON(t *testing.T, reports []questionReview) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"reviews": reports})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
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
	issues, err := validateQuestionReviews(reviewJSON(t, reports), questions, []int{0, 1, 2})
	if err != nil || len(issues) != 2 || issues[0].Index != 0 || issues[1].Index != 1 {
		t.Fatalf("wrong answer or ambiguous question passed: %+v %v", issues, err)
	}
	options := reviewInput(questions, []int{0})[0].Options
	payload, _ := json.Marshal(reviewInput(questions, []int{0}))
	if strings.Contains(string(payload), "authorAnswer") || strings.Contains(string(payload), "\"answer\"") {
		t.Fatal("reviewer received the author's answer key")
	}
	if options[0].Sentence != "The handler referred to paragraph two of the policy." ||
		options[1].Sentence != "The handler referred to paragraph second of the policy." {
		t.Fatal("review did not receive the actual completed alternatives", options)
	}
	// Correct indexing alone cannot make a false explanation acceptable.
	questions[0].Answer = 0
	issues, err = validateQuestionReviews(reviewJSON(t, reports[:1]), questions, []int{0})
	if err != nil || len(issues) != 1 {
		t.Fatal("inconsistent explanation passed", issues, err)
	}
}

func TestContentReviewRequiresCompleteUnambiguousReports(t *testing.T) {
	questions := []Exercise{{Answer: 0}}
	for _, change := range []func(*questionReview){
		func(r *questionReview) { r.Index = nil },
		func(r *questionReview) { r.Index = answerIndex(9) },
		func(r *questionReview) { r.ExplanationConsistent = nil },
		func(r *questionReview) { r.LessonMatches = nil },
		func(r *questionReview) { r.Options = r.Options[:3] },
		func(r *questionReview) { r.Options[3].Index = answerIndex(0) },
		func(r *questionReview) { r.Options[0].Verdict = "probably" },
		func(r *questionReview) { r.Options[0].Reason = "" },
	} {
		report := reviewFixture(0, 0)
		change(&report)
		if _, err := validateQuestionReviews(reviewJSON(t, []questionReview{report}), questions, []int{0}); err == nil {
			t.Fatal("incomplete review was accepted", report)
		}
	}
	report := reviewFixture(0, 0)
	report.Options[1].Verdict = "uncertain"
	issues, err := validateQuestionReviews(reviewJSON(t, []questionReview{report}), questions, []int{0})
	if err != nil || len(issues) != 1 {
		t.Fatal("uncertain alternative was accepted", issues, err)
	}
}

func TestGenerationReviewsAndRepairsOnlyRejectedQuestions(t *testing.T) {
	phases := []string{}
	original := generationFixtureQuestions(0, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Messages[0].Content == questionReviewPrompt {
			phases = append(phases, "review")
			var data struct{ Questions []reviewQuestion }
			_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
			if len(phases) == 2 {
				if len(data.Questions) != 3 || data.Questions[1].Options[0].Sentence != completedExample(Exercise{Sentence: original[1].Sentence, Options: original[1].Options, Answer: 0}) {
					t.Error("review skipped completed alternatives")
				}
				reports := []questionReview{reviewFixture(0, 0), reviewFixture(1, 0, 1), reviewFixture(2, 0)}
				writeReviewAI(t, w, reports)
				return
			}
			if len(data.Questions) != 1 || data.Questions[0].Index != 1 {
				t.Error("unchanged questions were reviewed again", data)
			}
			writeReviewAI(t, w, []questionReview{reviewFixture(1, 0)})
			return
		}
		phases = append(phases, "generation")
		if len(phases) == 1 {
			writeAI(t, w, original)
			return
		}
		var data struct {
			Rejected   []rejectedQuestion `json:"rejectedQuestions"`
			Plan       []plannedScenario  `json:"scenarioPlan"`
			Allocation []RuleAllocation   `json:"questionAllocation"`
			Previous   []string           `json:"previousExamplesToAvoid"`
		}
		_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
		if len(data.Rejected) != 1 || data.Rejected[0].Index != 1 || len(data.Plan) != 1 ||
			data.Plan[0].QuestionIndex != 1 || data.Allocation[0].Count != 1 || len(data.Previous) != 2 {
			t.Error("repair changed the accepted slots or their plan", data)
		}
		replacement := generationFixtureQuestions(3, 4)
		replacement[0].QuestionIndex = answerIndex(1)
		writeAI(t, w, replacement)
	}))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "key", DeepSeekBase: server.URL}, Client: server.Client()}
	questions, err := g.GenerateInitial(context.Background(), generationFixtureInput())
	if err != nil || len(questions) != 3 {
		t.Fatal("review and repair failed", questions, err)
	}
	if !reflect.DeepEqual(phases, []string{"generation", "review", "generation", "review"}) {
		t.Fatal("missing independent review", phases)
	}
	if questions[0].Sentence != original[0].Sentence || questions[2].Sentence != original[2].Sentence ||
		questions[1].Sentence != generationFixtureQuestions(3, 4)[0].Sentence {
		t.Fatal("accepted questions changed or rejected question survived", questions)
	}
}

func TestUnavailableReviewDoesNotPublishOrRegenerateUncheckedQuestions(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		generationCalls, reviewCalls := 0, 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Messages []struct{ Content string } }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Messages[0].Content != questionReviewPrompt {
				generationCalls++
				questions := generationFixtureQuestions(0, 3)
				if generationCalls > 1 {
					for index := range questions {
						questions[index].QuestionIndex = answerIndex(index)
					}
				}
				writeAI(t, w, questions)
				return
			}
			reviewCalls++
			if malformed {
				writeAI(t, w, nil)
			} else {
				writeReviewAI(t, w, []questionReview{reviewFixture(0, 0, 1), reviewFixture(1, 0, 1), reviewFixture(2, 0, 1)})
			}
		}))
		g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "key", DeepSeekBase: server.URL}, Client: server.Client()}
		questions, err := g.GenerateInitial(context.Background(), generationFixtureInput())
		server.Close()
		if err == nil || len(questions) != 0 {
			t.Fatal("unchecked questions were published", questions)
		}
		if malformed && (generationCalls != 1 || reviewCalls != 2) {
			t.Fatal("review failure regenerated the draft", generationCalls, reviewCalls)
		}
		if !malformed && (generationCalls != 2 || reviewCalls != 2) {
			t.Fatal("repeated review rejection was bypassed", generationCalls, reviewCalls)
		}
	}
}

func TestReviewAndRepairPreserveQuestionIndicesAndAssignments(t *testing.T) {
	original := generationFixtureQuestions(0, 3)
	for _, replacement := range []wireQuestion{
		original[1],
		{QuestionIndex: answerIndex(0), RuleID: 2, SectionID: "2-1"},
		{QuestionIndex: answerIndex(1), RuleID: 2, SectionID: "2-2"},
	} {
		if _, err := mergeQuestionRepairs(original, []wireQuestion{replacement}, []reviewIssue{{Index: 1}}); err == nil {
			t.Fatal("repair changed an accepted slot or assignment", replacement)
		}
	}
	q := Exercise{Sentence: "Choose the correct sentence.", Options: []string{"They work.", "They works.", "They working.", "They working now."}, Answer: 0}
	if reviewInput([]Exercise{q}, []int{0})[0].Options[1].Sentence != q.Options[1] {
		t.Fatal("sentence-selection review rewrote an option")
	}
	if !strings.Contains(questionReviewPrompt, "accepted alternative") {
		t.Fatal("review prompt omitted alternative valid forms")
	}
}
