package grammar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestVocabularyRetriesKeepGrammarReview(t *testing.T) {
	original := []string{"die", "crash", "repair"}
	replacements := []string{"fridge", "cupboard", "window"}
	catalog := vocabularyCatalog{
		"home": {
			"elementary": {{Words: original}, {Words: []string{"DIE", "fridge", "cupboard", "window"}}},
			"advanced":   {{Words: []string{"wrong level"}}},
		},
		"school": {"elementary": {{Words: []string{"wrong scene"}}}},
	}
	job := questionJob{
		lesson: generationRule{RuleID: 1002, Level: "A2", Sections: []generationSection{{SectionID: "1002-2", Title: "Question tags"}}},
		scene:  plannedScenario{QuestionIndex: 46, RuleID: 1002, Scene: "home", Vocabulary: original},
	}
	for _, tc := range []struct {
		name   string
		passOn int32
	}{
		{"use replacement", 3},
		{"optional words", 4},
		{"ambiguous even with optional words", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var drafts, reviews atomic.Int32
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Messages []struct{ Content string } }
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
					t.Error("invalid model request", err)
					return
				}
				prompt, data := body.Messages[0].Content, body.Messages[1].Content
				if prompt == questionReviewPrompt {
					reviews.Add(1)
					verdict := reviewFixture(46, 0)
					if tc.passOn == 0 {
						verdict = reviewFixture(46, 0, 1)
					}
					writeReviewAI(t, w, []questionReview{verdict})
					return
				}
				n := drafts.Add(1)
				d := parseDraft(t, data)
				plan := d.ScenarioPlan[0]
				if d.ScenarioPlan[0].QuestionIndex != 46 || plan.RuleID != 1002 || plan.Scene != "home" || !reflect.DeepEqual(d.Lessons[0], job.lesson) {
					t.Errorf("changed assignment: %+v", d)
				}
				if n <= 2 {
					if !slices.Equal(plan.Vocabulary, original) || (n == 2 && len(d.RejectedQuestions) != 1) {
						t.Errorf("lost initial vocabulary or feedback: %+v", d)
					}
				} else {
					if len(plan.Vocabulary) != 3 || len(d.RejectedQuestions) != 0 {
						t.Errorf("stale vocabulary requirement: %+v", d)
					}
					for _, word := range replacements {
						if !slices.Contains(plan.Vocabulary, word) {
							t.Errorf("bad replacement: %v", plan.Vocabulary)
						}
					}
				}
				if strings.Contains(prompt, requiredVocabularyPrompt) != (n < 4) || strings.Contains(prompt, optionalVocabularyPrompt) != (n == 4) {
					t.Errorf("wrong vocabulary instruction on attempt %d", n)
				}
				q := wireQuestion{QuestionIndex: answerIndex(46), RuleID: 1002, SectionID: "1002-2",
					Sentence: "The washing machine is broken, ___?", Options: []string{"isn't it", "aren't they", "doesn't it", "isn't she"},
					Answer: answerIndex(0), Explanation: "An affirmative statement with is takes the negative tag isn't it."}
				if n == tc.passOn && n == 3 {
					q.Sentence = "The fridge is broken, ___?"
				}
				writeAI(t, w, []wireQuestion{q})
			}))
			defer model.Close()
			g := Generator{Vocabulary: catalog, Client: model.Client()}
			slot := &questionResult{job: job}
			g.generateQuestions(context.Background(), modelEndpoint{base: model.URL}, []*questionResult{slot}, newQuestionSet(nil), 1)
			q, err := slot.question, slot.err
			var api *APIError
			if tc.passOn == 0 {
				if !errors.As(err, &api) || api.Code != "AI_QUESTION_RETRY" || q.ID != "" {
					t.Fatal("ambiguous question escaped review", q, err)
				}
			} else if err != nil || q.ID == "" || q.Options[q.Answer] != "isn't it" {
				t.Fatal("failed to recover question", q, err)
			}
			wantDrafts := tc.passOn
			if wantDrafts == 0 {
				wantDrafts = maxQuestionAttempts
			}
			if reviews.Load() != 1 || drafts.Load() != wantDrafts {
				t.Fatal("unexpected drafts or reviews", drafts.Load(), reviews.Load())
			}
			if !slices.Equal(job.scene.Vocabulary, []string{"die", "crash", "repair"}) || job.optionalVocabulary {
				t.Fatal("modified the original job", job)
			}
		})
	}
}

func TestRefillLastQuestionAfterVocabularyFailures(t *testing.T) {
	store, root := integrationStore(t)
	ctx := context.Background()
	guest, _ := newOpaqueToken()
	owner := "guest:" + tokenHash(guest)
	cleanupBillingOwner(t, store, owner)
	input := TrainingInput{RuleIDs: []int{1002}, SectionIDs: []string{"1002-2"}, Count: 50, Provider: "deepseek", Scene: "home", Scenes: []string{"home"}}
	seed := VocabularyUnit{Book: "elementary", Unit: 36, Scene: "home", Words: []string{"die", "crash", "repair"}}
	plan := &GenerationPlan{Input: input, Allocation: []RuleAllocation{{RuleID: 1002, Count: 50}}, Remaining: []int{46}}
	session := Session{ID: NewID(), Owner: owner, RuleIDs: input.RuleIDs, SectionIDs: input.SectionIDs, Scene: input.Scene,
		Provider: input.Provider, QuestionCount: input.Count, GenerationPlan: plan, GenerationStatus: "failed", GenerationError: "retry"}
	for i := range input.Count {
		plan.Vocabulary = append(plan.Vocabulary, seed)
		if i != 46 {
			session.Questions = append(session.Questions, Exercise{ID: NewID(), RuleID: 1002, SectionID: "1002-2",
				Sentence: "You can repair it, ___?", Options: []string{"can't you", "did she", "aren't we", "was he"}, Explanation: "Match the modal."})
		}
	}
	if err := store.SaveSession(ctx, &session); err != nil {
		t.Fatal(err)
	}
	for _, q := range session.Questions {
		if _, err := store.SubmitAnswer(ctx, session.ID, owner, q.ID, 0); err != nil {
			t.Fatal(err)
		}
	}
	before, err := store.GetSession(ctx, session.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	var drafts atomic.Int32
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := readDraft(t, r)
		n := drafts.Add(1)
		if d.ScenarioPlan[0].VocabularyOptional != (n == 2) || !slices.Equal(d.ScenarioPlan[0].Vocabulary, seed.Words) {
			t.Error("retry must keep the original words, optional only on the last draft")
		}
		if d.ScenarioPlan[0].QuestionIndex != 46 || d.Lessons[0].Sections[0].SectionID != "1002-2" || len(d.PreviousExamplesToAvoid) != 4 {
			t.Error("lost the missing position, section or prior questions")
		}
		writeAI(t, w, []wireQuestion{{QuestionIndex: answerIndex(46), RuleID: 1002, SectionID: "1002-2",
			Sentence: "You locked the back door, ___?", Options: []string{"didn't you", "haven't they", "had she", "do we"},
			Answer: answerIndex(0), Explanation: "The positive simple past takes a negative tag with did."}})
	}))
	defer model.Close()
	cfg := Config{DeepSeekKey: "test", DeepSeekBase: model.URL, DataRoot: root}
	g, err := LoadGenerator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	api := NewServer(cfg, store, g)
	defer api.StopAIQueue()
	h := api.Handler()
	path := "training/" + session.ID + "/refill"
	refill := map[string]int{"generatedCount": 49}
	ticket := aiPost(t, h, path, guest, refill, 202)
	awaitAI(t, h, guest, ticket, 201)
	billingTestCall(t, h, path, refill, "", guest, 200)
	after, err := store.GetSession(ctx, session.ID, owner)
	if err != nil || len(after.Questions) != 50 || after.CompletedAt != nil || after.GenerationStatus != "complete" || after.GenerationError != "" {
		t.Fatal("failed to append exactly one unanswered exercise", err)
	}
	if !reflect.DeepEqual(before.Questions, after.Questions[:49]) || !reflect.DeepEqual(before.Attempts, after.Attempts) ||
		len(after.GenerationPlan.Remaining) != 0 || !reflect.DeepEqual(before.GenerationPlan.Vocabulary, after.GenerationPlan.Vocabulary) {
		t.Fatal("changed prior exercises, answers or saved vocabulary")
	}
	if drafts.Load() != 2 || after.Billing == nil || after.Billing.Settled != 2 || after.Billing.Held != 0 {
		t.Fatal("unexpected attempts or settlement for the last question", drafts.Load(), after.Billing)
	}
}

func TestVocabularyRetriesWithoutAlternativesAndCustomTopics(t *testing.T) {
	job := questionJob{scene: plannedScenario{Scene: "life", Vocabulary: []string{"check-in"}}}
	catalog := vocabularyCatalog{"home": {"elementary": {{Words: []string{"Check in"}}}}}
	if job.retryVocabulary(catalog, 2) || !job.requiresVocabulary() || !job.retryVocabulary(catalog, 3) || job.requiresVocabulary() {
		t.Fatal("a small catalog must still allow the optional final attempt")
	}
	job = questionJob{scene: plannedScenario{Scene: "custom", Vocabulary: []string{"title"}}}
	if job.requiresVocabulary() || job.retryVocabulary(catalog, 2) || job.retryVocabulary(catalog, 3) {
		t.Fatal("custom topics already use optional vocabulary")
	}
}
