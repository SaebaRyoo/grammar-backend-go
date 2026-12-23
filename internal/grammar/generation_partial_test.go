package grammar

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPartialGenerationPersistsApprovedQuestionsAndResumesMissingSlot(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		count, reject, partialCost, total int
	}{
		{"initial", 7, 1, 17, 29},
		{"refill", 12, 7, 39, 51},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, root := integrationStore(t)
			catalog, err := loadVocabulary(root)
			if err != nil {
				t.Fatal(err)
			}
			examples := incrementalExamples()
			drafts := make([]atomic.Int32, tc.count)
			reviews := make([]atomic.Int32, tc.count)
			var firstPlan, replacementPlan atomic.Pointer[plannedScenario]
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Messages []struct{ Content string } }
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
					t.Errorf("unexpected model request: %v", err)
					return
				}
				if body.Messages[0].Content == questionReviewPrompt {
					var data struct{ Questions []reviewQuestion }
					if err := json.Unmarshal([]byte(body.Messages[1].Content), &data); err != nil || len(data.Questions) != 1 {
						t.Error("expected an independent review")
						return
					}
					i := data.Questions[0].Index
					verdict := reviewFixture(i, 0)
					if reviews[i].Add(1) <= maxQuestionAttempts && i == tc.reject {
						verdict = reviewFixture(i, 0, 1)
					}
					writeReviewAI(t, w, []questionReview{verdict})
					return
				}
				d := parseDraft(t, body.Messages[1].Content)
				i, plan := d.index(), d.ScenarioPlan[0]
				attempt := drafts[i].Add(1)
				if i == tc.reject {
					// Rewrites may change words locally. Resuming from the
					// database must still recover the original assignment.
					want := &firstPlan
					if attempt == 3 || attempt == 4 {
						initial := firstPlan.Load()
						if plan.Scene != initial.Scene || plan.RuleID != initial.RuleID || slices.Equal(plan.Vocabulary, initial.Vocabulary) {
							t.Errorf("wrong replacement plan for position %d: %+v", i, plan)
						}
						want = &replacementPlan
					}
					if !want.CompareAndSwap(nil, &plan) && !reflect.DeepEqual(*want.Load(), plan) {
						t.Errorf("unexpected plan for position %d on attempt %d", i, attempt)
					}
				}
				if attempt > 1 && attempt <= maxQuestionAttempts && len(d.RejectedQuestions) != 1 {
					t.Error("lost review feedback for current draft")
				}
				first, rest, _ := strings.Cut(examples[i], " ")
				q := generationFixtureQuestions(0, 1)[0]
				q.Sentence = "___ " + rest + " (" + plan.Vocabulary[0] + ")"
				q.Options[0] = first
				q.QuestionIndex = answerIndex(i)
				writeAI(t, w, []wireQuestion{q})
			}))
			defer model.Close()
			cfg := Config{DeepSeekKey: "test", DeepSeekModel: "partial-" + NewID(), DeepSeekBase: model.URL, DataRoot: root}
			newHandler := func() http.Handler {
				g := &Generator{Config: cfg, Content: generationFixtureContent(), Vocabulary: catalog, Client: model.Client()}
				return NewServer(cfg, store, g).Handler()
			}
			h := newHandler()
			priceID := NewID()
			if _, err = store.DB.Exec("INSERT INTO billing_prices(id,provider,model,batch_prices,currency,note,created_at) VALUES($1,'deepseek',$2,'[3,7,12,17,22]','CNY','test',now()+interval '1 minute')", priceID, cfg.DeepSeekModel); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := store.DB.Exec("DELETE FROM billing_prices WHERE id=$1", priceID); err != nil {
					t.Error(err)
				}
			})
			guest, err := newOpaqueToken()
			if err != nil {
				t.Fatal(err)
			}
			owner := "guest:" + tokenHash(guest)
			cleanupBillingOwner(t, store, owner)
			input := trialInput(tc.count)
			input.Scene, input.Scenes = "travel", []string{"travel", "food", "school"}
			var session Session
			decode := func(raw []byte) {
				t.Helper()
				session = Session{}
				if err := json.Unmarshal(raw, &session); err != nil {
					t.Fatal(err)
				}
				if session.GenerationPlan != nil || strings.Contains(string(raw), "\"generationPlan\"") {
					t.Fatal("private plan leaked")
				}
			}
			decode(billingTestCall(t, h, "training", input, "", guest, 201))
			base := "training/" + session.ID
			answered := 0
			gradeUntilTwoRemain := func() {
				t.Helper()
				for answered < len(session.Questions)-2 {
					billingTestCall(t, h, base+"/answer", map[string]any{"questionId": session.Questions[answered].ID, "choice": 0}, "", guest, 200)
					answered++
				}
			}
			refill := func(cursor, status int) {
				t.Helper()
				decode(billingTestCall(t, h, base+"/refill", map[string]int{"generatedCount": cursor}, "", guest, status))
			}
			if tc.reject >= 5 {
				gradeUntilTwoRemain()
				refill(5, 201)
			}
			delivered := tc.count - 3
			if len(session.Questions) != delivered || session.GenerationStatus != "pending" || session.Billing == nil ||
				session.Billing.Settled != tc.partialCost || session.Billing.Held != tc.total-tc.partialCost || session.Billing.NeedsConfirmation {
				t.Fatalf("partial delivery: %d/%d status %s billing %+v", len(session.Questions), tc.count, session.GenerationStatus, session.Billing)
			}
			saved, err := store.GetSession(context.Background(), session.ID, owner)
			if err != nil || saved == nil || saved.GenerationPlan == nil || !slices.Equal(saved.GenerationPlan.Remaining, []int{tc.reject, tc.count - 2, tc.count - 1}) {
				t.Fatalf("lost missing positions: %v", err)
			}
			for i, q := range session.Questions {
				position := i
				if i >= tc.reject {
					position++
				}
				_, rest, _ := strings.Cut(examples[position], " ")
				if !strings.Contains(q.Sentence, rest) {
					t.Errorf("wrong approved question at %d: %s", i, q.Sentence)
				}
			}
			// Reopen with no worker state. Only the database plan can identify the hole.
			h = newHandler()
			if tc.reject >= 5 {
				refill(5, 200)
			}
			gradeUntilTwoRemain()
			refill(delivered, 201)
			refill(delivered, 200)
			if len(session.Questions) != tc.count || len(session.Attempts) != answered || session.GenerationStatus != "complete" || session.Billing == nil ||
				session.Billing.Settled != tc.total || session.Billing.Held != 0 || session.Billing.Released != 0 {
				t.Fatalf("resumed delivery: %d/%d status %s billing %+v", len(session.Questions), tc.count, session.GenerationStatus, session.Billing)
			}
			for i, q := range saved.Questions {
				if q.ID != session.Questions[i].ID {
					t.Fatalf("replaced approved question %d", i)
				}
			}
			var deliveredCalls, totalCalls int
			if err := store.DB.QueryRow("SELECT count(*) FILTER (WHERE delivered),count(*) FROM billing_usage WHERE session_id=$1", session.ID).Scan(&deliveredCalls, &totalCalls); err != nil {
				t.Fatal(err)
			}
			if deliveredCalls != 2*tc.count || totalCalls != 2*(tc.count+maxQuestionAttempts) {
				t.Errorf("usage for delivered drafts and reviews: %d of %d", deliveredCalls, totalCalls)
			}
			for i := range tc.count {
				want := int32(1)
				if i == tc.reject {
					want += maxQuestionAttempts
				}
				if drafts[i].Load() != want || reviews[i].Load() != want {
					t.Errorf("slot %d got %d drafts and %d reviews, want %d each", i, drafts[i].Load(), reviews[i].Load(), want)
				}
			}
		})
	}
}

func TestConcurrentDuplicatesRewriteOnlyOneQuestion(t *testing.T) {
	var count atomic.Int32
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		d := readDraft(t, r)
		i := d.index()
		if i < 2 {
			i = 0
			if len(d.RejectedQuestions) == 1 {
				if d.RejectedQuestions[0].Feedback != duplicateFeedback {
					t.Error("missing duplicate reason")
				}
				i = 3
			}
		}
		writeAI(t, w, generationFixtureQuestions(i, i+1))
	}))
	defer model.Close()
	g := Generator{Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}, Content: generationFixtureContent(), Client: model.Client()}
	qs, err := g.GenerateInitial(context.Background(), generationFixtureInput())
	if err != nil || len(qs) != 3 || count.Load() != 4 || qs[0].Sentence == qs[1].Sentence {
		t.Fatalf("concurrent duplicates: %v, delivered %d, generated %d", err, len(qs), count.Load())
	}
}

// Exercise the shared limit across two independent training sessions. The
// second session must be able to leave the queue even while all slots are in use.
func TestGenerationCancellationReleasesWorkers(t *testing.T) {
	started := make(chan struct{}, 10)
	release := make(chan struct{})
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := readDraft(t, r)
		started <- struct{}{}
		select {
		case <-release:
			i := d.index()
			writeAI(t, w, generationFixtureQuestions(i, i+1))
		case <-r.Context().Done():
		}
	}))
	defer model.Close()
	defer close(release)
	g := Generator{Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}, Content: generationFixtureContent(), Client: model.Client()}
	input := generationFixtureInput()
	input.Count = 5
	start := func() (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := g.GenerateInitial(ctx, input)
			result <- err
		}()
		return cancel, result
	}
	expectCanceled := func(done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != context.Canceled {
				t.Errorf("request not canceled: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("canceled request blocked")
		}
	}
	cancelFirst, first := start()
	defer cancelFirst()
	for range 5 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("five independent questions did not start")
		}
	}
	cancelSecond, second := start()
	defer cancelSecond()
	select {
	case <-started:
		t.Fatal("more than five model requests in flight")
	case <-time.After(50 * time.Millisecond):
	}
	cancelSecond()
	expectCanceled(second)
	cancelFirst()
	expectCanceled(first)
	if len(exerciseRequests) != 0 {
		t.Fatal("model slots leaked after cancellation")
	}
}
