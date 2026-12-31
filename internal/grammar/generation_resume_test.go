package grammar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResumePrioritizesNewSlotsAndLimitsOnlyRepeatedDrafts(t *testing.T) {
	fresh, repeats := schedulePending([]int{1, 5, 6, 7, 8, 9, 10}, []int{1}, 4)
	if !slices.Equal(fresh, []int{5, 6, 7, 8, 9, 10}) || !slices.Equal(repeats, []int{1}) {
		t.Fatal("a rejected slot would be retried before new slots", fresh, repeats)
	}
	fresh, repeats = schedulePending([]int{30}, nil, 49)
	if len(fresh) > 0 || !slices.Equal(repeats, []int{30}) {
		t.Fatal("lost the missing slot of an older plan")
	}
	var calls [3]atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := readDraft(t, r)
		qs := d.fixture()
		for j, slot := range d.ScenarioPlan {
			n := calls[slot.QuestionIndex].Add(1)
			if n == 1 && (slot.ValidationReminder != "") != (slot.QuestionIndex == 2) {
				t.Error("wrong resume instruction", slot.QuestionIndex)
			}
			qs[j].Options = nil
		}
		writeAI(t, w, qs)
	}))
	defer model.Close()
	g := Generator{Content: generationFixtureContent(), Client: model.Client(), Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}}
	input := generationFixtureInput()
	input.deferred = []int{2}
	_, err := g.generatePlanned(context.Background(), input, nil, []int{0, 1, 2}, 5)
	if err == nil || calls[0].Load() != 4 || calls[1].Load() != 4 || calls[2].Load() != 2 {
		t.Fatalf("retry changed fresh slot budgets or exceeded its own: %v, %d/%d/%d", err, calls[0].Load(), calls[1].Load(), calls[2].Load())
	}
}

// Reproduce the failure at 49/50. The independent verdict is complete,
// but an annotation is initially missing and the repair may be malformed.
func TestLastConjunctionKeepsOnlyValidAnnotations(t *testing.T) {
	for _, valid := range []bool{true, false} {
		var drafts, audits, fixes atomic.Int32
		const sentence = "We booked a family holiday ___ the fares were low."
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Messages []struct{ Content string } }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
				t.Error("bad request")
				return
			}
			raw := body.Messages[1].Content
			switch body.Messages[0].Content {
			case questionReviewPrompt:
				audits.Add(1)
				if strings.Contains(raw, `"structureIssue"`) || strings.Contains(raw, `"answer"`) {
					t.Error("incomplete independent review")
				}
				writeReviewAI(t, w, []questionReview{reviewFixture(30, 2)})
			case structureRepairPrompt:
				fixes.Add(1)
				var data struct{ StructureRepairs []structureRepair }
				if json.Unmarshal([]byte(raw), &data) != nil || len(data.StructureRepairs) != 1 || data.StructureRepairs[0].Index != 30 ||
					data.StructureRepairs[0].Sentence != sentence || strings.Contains(raw, "because") || strings.Contains(raw, "explanation") {
					t.Error("repair lost original stem or received the answer")
				}
				kind := "adverbial_clause"
				if !valid {
					kind = "adverb_phrase"
				}
				report := map[string]any{"questionIndex": 30, "spans": map[string]any{"sentence": []repairSpan{
					{End: 1, Role: "subject"}, {End: 2, Role: "predicate"}, {End: 5, Role: "object"},
					{End: 10, Role: "adverbial", Kind: kind, Children: []repairSpan{
						{End: 6, Role: "connector"}, {End: 8, Role: "subject"}, {End: 9, Role: "predicate"}, {End: 10, Role: "predicative"},
					}},
				}}}
				content, _ := json.Marshal(map[string]any{"reviews": []any{report}})
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": string(content)}}}})
			default:
				drafts.Add(1)
				d := parseDraft(t, raw)
				if len(d.ScenarioPlan) != 1 || d.ScenarioPlan[0].QuestionIndex != 30 || d.ScenarioPlan[0].SectionID != "26-2" || d.ScenarioPlan[0].ValidationReminder == "" {
					t.Error("wrong missing lesson")
				}
				writeAI(t, w, []wireQuestion{{QuestionIndex: answerIndex(30), RuleID: 26, SectionID: "26-2", Sentence: sentence, Options: []string{"despite", "because of", "because", "due to"}, Answer: answerIndex(2), Explanation: "Because introduces the reason. 后接表示原因的完整从句。", Structure: &SentenceStructure{}}})
			}
		}))
		g := Generator{Content: &Content{Rules: []Rule{{ID: 26, Level: "B1", Sections: []Section{{ID: "26-2", Text: "Choose the appropriate conjunction."}}}}}, Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}, Client: model.Client()}
		input := TrainingInput{RuleIDs: []int{26}, Count: 50, Provider: "deepseek", Scene: "travel"}
		previous := make([]Exercise, 49)
		for i := range previous {
			previous[i] = Exercise{RuleID: 26, Sentence: "I saw a film."}
		}
		b, err := g.generatePlanned(context.Background(), input, previous, []int{30}, 5)
		model.Close()
		if drafts.Load() != 1 || audits.Load() != 1 || fixes.Load() != 1 {
			t.Fatalf("unnecessary calls: %d/%d/%d, %v", drafts.Load(), audits.Load(), fixes.Load(), err)
		}
		if err != nil || len(b.questions) != 1 || len(b.remaining) != 0 || completedExample(b.questions[0]) != "We booked a family holiday because the fares were low." {
			t.Fatal("reviewed last exercise was lost", err)
		}
		if (b.questions[0].Structure != nil) != valid || valid && prepareQuestionStructure(&b.questions[0]) != nil {
			t.Fatal("missing or invalid clause analysis")
		}
	}
}

func TestProviderServerErrorDoesNotRedraftOrSuggestChangingCredentials(t *testing.T) {
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer model.Close()
	g := Generator{Content: generationFixtureContent(), Client: model.Client(), Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}}
	questions, err := g.GenerateInitial(context.Background(), generationFixtureInput())
	var api *APIError
	if !errors.As(err, &api) || api.Code != "AI_PROVIDER_UNAVAILABLE" || calls.Load() != 1 || len(questions) > 0 || strings.Contains(api.Message, "key") {
		t.Fatal("wrong diagnosis or extra generation calls", calls.Load(), err)
	}
}

func TestMixedRetryStillRequiresEveryMissingVerdict(t *testing.T) {
	set := newQuestionSet(nil)
	draft := func(index int) *questionDraft {
		return &questionDraft{slot: &questionResult{job: questionJob{scene: plannedScenario{QuestionIndex: index}, lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}}},
			question:       Exercise{Sentence: "Choose the correct sentence.", Options: []string{"They work.", "They works.", "They working.", "They to work."}, Answer: 0},
			structureIssue: "missing structure"}
	}
	approved, unchecked := draft(0), draft(1)
	first := json.RawMessage(`{"questionIndex":0,"verdicts":["valid","invalid","invalid","invalid"],"explanationConsistent":true,"lessonMatches":true,"structure":["wrong shape"]}`)
	if err := approved.applyReview(first, set); err == nil || !approved.contentApproved || approved.slot.question.ID != "" {
		t.Fatal("lost valid verdict or released malformed structure")
	}
	request := reviewRequestFor([]*questionDraft{approved, unchecked}, 2)
	data := request.data.(map[string]any)
	repairs := data["structureRepairs"].([]structureRepair)
	reviews := data["questions"].([]reviewQuestion)
	if len(repairs) != 1 || repairs[0].Index != 0 || len(repairs[0].Options) != 4 || repairs[0].Options[1] != "They works." ||
		len(reviews) != 1 || reviews[0].Index != 1 || request.purpose != "review" {
		t.Fatal("mixed request lost its review assignments")
	}
	structure := SentenceStructure{}
	for _, s := range approved.question.Options {
		structure.Options = append(structure.Options, fixtureStructure(s).Sentence)
	}
	repair := func(index int) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{"questionIndex": index, "structure": structure})
		return raw
	}
	if unchecked.applyReview(repair(1), set) == nil || unchecked.contentApproved || unchecked.slot.question.ID != "" {
		t.Fatal("annotation alone bypassed independent review")
	}
	if approved.applyReview(repair(1), set) == nil || approved.slot.question.ID != "" {
		t.Fatal("wrong index approved")
	}
	if err := approved.applyReview(repair(0), set); err != nil || approved.slot.question.ID == "" || validateSentenceStructure(approved.slot.question) != nil {
		t.Fatal("whole-sentence repairs failed", err)
	}
}

func TestAnnotationFailureDoesNotBlockGradingOrEnterTheLibrary(t *testing.T) {
	store, _ := integrationStore(t)
	for _, valid := range []bool{false, true} {
		guest, _ := newOpaqueToken()
		owner := "guest:" + tokenHash(guest)
		cleanupBillingOwner(t, store, owner)
		input := generationFixtureInput()
		input.Scene = "work"
		plan := &GenerationPlan{Input: input, Allocation: []RuleAllocation{{RuleID: 2, Count: 3}}, Remaining: []int{2}}
		session := &Session{ID: NewID(), Owner: owner, RuleIDs: input.RuleIDs, SectionIDs: input.SectionIDs, Provider: input.Provider, Scene: input.Scene, QuestionCount: 3, GenerationPlan: plan,
			Questions: []Exercise{libraryFixture("monthly"), libraryFixture("annual")}}
		if err := store.SaveSession(context.Background(), session); err != nil {
			t.Fatal(err)
		}
		const stem = "She ___ letters after lunch."
		var repairs atomic.Int32
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Messages []struct{ Content string } }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 {
				t.Error("bad request")
				return
			}
			switch body.Messages[0].Content {
			case questionReviewPrompt:
				writeReviewAI(t, w, []questionReview{reviewFixture(2, 0)})
			case structureRepairPrompt:
				var parts *SentenceStructure
				repairs.Add(1)
				if valid {
					parts = fixtureStructure(stem)
				}
				writeReviewAI(t, w, []questionReview{{Index: answerIndex(2), Structure: parts}})
			default:
				writeAI(t, w, []wireQuestion{{QuestionIndex: answerIndex(2), RuleID: 2, SectionID: "2-1", Sentence: stem, Options: []string{"writes", "writing", "write", "to write"}, Answer: answerIndex(0), Explanation: "Use writes for a routine. 主语为第三人称单数。", Structure: &SentenceStructure{}}})
			}
		}))
		cfg := Config{DeepSeekKey: "test", DeepSeekBase: model.URL, DeepSeekModel: "repair-test-" + NewID()}
		vocab := vocabularyCatalog{"work": {"elementary": {{Book: "elementary", Unit: 1, Scene: "work", Words: []string{"letters"}}}}}
		api := NewServer(cfg, store, &Generator{Content: generationFixtureContent(), Config: cfg, Client: model.Client(), Vocabulary: vocab})
		h := api.Handler()
		defer api.StopAIQueue()
		defer model.Close()
		path := "training/" + session.ID + "/refill"
		awaitAI(t, h, guest, aiPost(t, h, path, guest, map[string]int{"generatedCount": 2}, 202), 201)
		ctx := context.Background()
		final, err := store.GetSession(ctx, session.ID, owner)
		if err != nil || final == nil || len(final.Questions) != 3 || final.GenerationStatus != "complete" || final.GenerationError != "" ||
			len(final.GenerationPlan.AwaitingStructure) != 0 || len(final.GenerationPlan.Remaining) != 0 {
			t.Fatal("annotation failure interrupted delivery", err)
		}
		q := final.Questions[2]
		public := PublicSession(final)["questions"].([]map[string]any)[2]
		_, annotated := public["structure"]
		if annotated != valid || (q.Structure != nil) != valid || public["answer"] != nil || public["explanation"] != nil ||
			q.Sentence != stem || q.Options[q.Answer] != "writes" || repairs.Load() != 1 {
			t.Fatal("wrong exercise or answer/annotation exposure")
		}
		for _, item := range final.Questions {
			graded, err := store.SubmitAnswer(ctx, session.ID, owner, item.ID, item.Answer)
			if err != nil || !graded.Correct || graded.Explanation != item.Explanation {
				t.Fatal("exercise is not gradable", err)
			}
		}
		var calls, delivered, issues int
		expected := 2
		if valid {
			expected = 3
		}
		if err := store.DB.QueryRow(`SELECT COUNT(*),COUNT(*) FILTER(WHERE delivered),COUNT(*) FILTER(WHERE NOT delivered AND validation_error<>'') FROM billing_usage WHERE session_id=$1`, session.ID).Scan(&calls, &delivered, &issues); err != nil || calls != 3 || delivered != expected || issues != 3-expected {
			t.Fatalf("usage: %d calls, %d delivered, %d failures, %v", calls, delivered, issues, err)
		}
		if _, err := store.SyncQuestionLibrary(ctx); err != nil {
			t.Fatal(err)
		}
		var archived bool
		if err := store.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM question_library_uses WHERE question_id=$1)`, q.ID).Scan(&archived); err != nil || archived != valid {
			t.Fatal("plain exercise archived or validated exercise lost", archived, err)
		}
		lib := libraryReader{store: store, owner: owner}
		seen, err := lib.seen(ctx)
		if err != nil || !seen[exampleKey(q)] {
			t.Fatal("delivered question not excluded from later training", err)
		}
	}
}

func TestRepairWordBoundariesPreserveSourcesAndRejectIncompleteSpans(t *testing.T) {
	q := Exercise{Sentence: "  Zoë\t___\u00a0when it rains.  "}
	const complete = `{"sentence":[{"end":1,"role":"subject"},{"end":2,"role":"predicate"},{"end":5,"role":"adverbial","kind":"adverbial_clause","children":[{"end":3,"role":"connector"},{"end":4,"role":"subject"},{"end":5,"role":"predicate"}]}]}`
	var err error
	q.Structure, err = restoreStructure(q, []byte(complete))
	if err != nil || validateSentenceStructure(q) != nil || prepareQuestionStructure(&q) != nil || q.Structure.Sentence[1].Text != "___\u00a0" {
		t.Fatal("lost original punctuation, unicode or spacing", err)
	}
	for _, bad := range []string{
		strings.Replace(complete, `"end":1`, `"end":0`, 1),
		strings.Replace(complete, `"end":2`, `"end":1`, 1),
		strings.Replace(complete, `"end":3`, `"end":2`, 1),
		strings.Replace(complete, `"end":4`, `"end":6`, 1),
		strings.Replace(complete, `"end":2`, `"end":2,"text":"runs"`, 1),
		strings.ReplaceAll(complete, `"end":5`, `"end":4`),
		strings.Replace(complete, `"end":5`, `"end":25`, 1),
	} {
		if _, err := restoreStructure(q, []byte(bad)); err == nil {
			t.Fatal("invalid span accepted", bad)
		}
	}
	q = Exercise{Sentence: "Choose a correct sentence.", Options: []string{"They walk.", "They walks.", "They walking.", "They walked."}}
	const parts = `[{"end":1,"role":"subject"},{"end":2,"role":"predicate"}]`
	for n := 3; n <= 4; n++ {
		raw := `{"options":[` + strings.Repeat(parts+",", n-1) + parts + `]}`
		q.Structure, err = restoreStructure(q, []byte(raw))
		if n == 3 && err == nil || n == 4 && (err != nil || validateSentenceStructure(q) != nil || prepareQuestionStructure(&q) != nil) {
			t.Fatal("incorrect option coverage", n, err)
		}
	}
}

func TestDeferredSlotWaitsUntilAllFiveNewPositionsWereTried(t *testing.T) {
	var attempts [7]atomic.Int32
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := readDraft(t, r)
		for _, assignment := range d.ScenarioPlan {
			attempts[assignment.QuestionIndex].Add(1)
		}
		writeAI(t, w, d.fixture())
	}))
	defer model.Close()
	g := Generator{Content: generationFixtureContent(), Client: model.Client(), Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}}
	input := generationFixtureInput()
	input.Count = 7
	// Slot 1 was the last in a partial window and cannot be inferred by
	// comparing its index to the number of questions already delivered.
	input.deferred = []int{1}
	prev := []Exercise{{RuleID: 2, Sentence: generationExamples()[0]}}
	first, err := g.generatePlanned(context.Background(), input, prev, []int{1, 2, 3, 4, 5, 6}, 5)
	if err != nil || len(first.questions) != 5 || !slices.Equal(first.remaining, []int{1}) ||
		!slices.Equal(first.deferred, []int{1}) || attempts[1].Load() != 0 {
		t.Fatal("a failed slot displaced untried work", first.remaining, first.deferred, err)
	}
	input.deferred = first.deferred
	last, err := g.generatePlanned(context.Background(), input, append(prev, first.questions...), first.remaining, 5)
	if err != nil || len(last.questions) != 1 || len(last.remaining) != 0 || len(last.deferred) != 0 ||
		completedExample(last.questions[0]) != generationExamples()[1] {
		t.Fatal("could not resume deferred slot", err)
	}
	for i := 1; i < len(attempts); i++ {
		if attempts[i].Load() != 1 {
			t.Fatalf("slot %d drafted %d times", i, attempts[i].Load())
		}
	}
}

// A fully rejected refill must advance the queue even though the delivered
// cursor stays at 37. No draft passes content validation here.
func TestFailedRefillsRotateAllThirteenOutstandingSlots(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	guest, _ := newOpaqueToken()
	owner := "guest:" + tokenHash(guest)
	cleanupBillingOwner(t, store, owner)
	input := generationFixtureInput()
	input.Scene, input.Count = "work", 50
	plan := &GenerationPlan{Input: input, Allocation: []RuleAllocation{{RuleID: 2, Count: 50}},
		Remaining: []int{1, 5, 7, 12, 17, 20, 21, 32, 36, 38, 42, 43, 46},
		Deferred:  []int{20, 21, 32, 36, 38, 42, 43, 46, 1, 5, 7, 12, 17}}
	session := &Session{ID: NewID(), Owner: owner, RuleIDs: input.RuleIDs, SectionIDs: input.SectionIDs, Provider: input.Provider,
		Scene: input.Scene, QuestionCount: input.Count, GenerationPlan: plan, GenerationStatus: "failed"}
	for range 37 {
		session.Questions = append(session.Questions, libraryFixture(NewID()))
	}
	if err := store.SaveSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	for _, q := range session.Questions {
		if _, err := store.SubmitAnswer(ctx, session.ID, owner, q.ID, 0); err != nil {
			t.Fatal(err)
		}
	}

	var drafts [50]atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, slot := range readDraft(t, r).ScenarioPlan {
			drafts[slot.QuestionIndex].Add(1)
		}
		writeAI(t, w, nil)
	}))
	defer model.Close()
	cfg := Config{DeepSeekKey: "test", DeepSeekBase: model.URL, DeepSeekModel: "rotate-" + NewID()}
	api := NewServer(cfg, store, &Generator{Content: generationFixtureContent(), Config: cfg, Client: model.Client()})
	defer api.StopAIQueue()
	h := api.Handler()
	queue := slices.Clone(plan.Deferred)
	for round := 1; round <= 4; round++ {
		var quote BillingQuote
		if err := json.Unmarshal(billingTestCall(t, h, "billing/quotes", map[string]string{"sessionId": session.ID}, "", guest, 201), &quote); err != nil {
			t.Fatal(err)
		}
		post := map[string]any{"generatedCount": 37, "quoteId": quote.ID}
		awaitAI(t, h, guest, aiPost(t, h, "training/"+session.ID+"/refill", guest, post, 202), 502)
		current, err := store.GetSession(ctx, session.ID, owner)
		if err != nil || current == nil || current.GenerationPlan == nil {
			t.Fatal("missing session", err)
		}
		saved := current.GenerationPlan
		if len(current.Questions) != 37 || len(current.Attempts) != 37 || current.GenerationStatus != "failed" || !slices.Equal(saved.Remaining, plan.Remaining) {
			t.Fatalf("round %d changed progress", round)
		}
		for i := range drafts {
			want := 0
			if slices.Contains(queue[:5], i) {
				want = maxResumedAttempts
			}
			if got := drafts[i].Swap(0); int(got) != want {
				t.Fatalf("round %d slot %d got %d drafts, want %d", round, i, got, want)
			}
		}
		queue = slices.Concat(queue[5:], queue[:5])
		if !slices.Equal(saved.Deferred, queue) {
			t.Fatalf("round %d left queue %v, want %v", round, saved.Deferred, queue)
		}
	}
}

// At 43/50 two already reviewed drafts were inside the seven outstanding
// positions. Reuse them even if fresh generation for the other slots fails.
func TestApprovedDraftsAt43ResumeWithoutModelOrNewReview(t *testing.T) {
	var requested [50]atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, slot := range readDraft(t, r).ScenarioPlan {
			requested[slot.QuestionIndex].Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer model.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}, Client: model.Client()}
	input := generationFixtureInput()
	input.Count, input.Scene = 50, "work"
	input.deferred = []int{38, 42, 43, 46, 1, 7, 32}
	old := make([]Exercise, 43)
	for i := range old {
		old[i] = libraryFixture("monthly")
	}
	input.awaitingStructure = map[int]wireQuestion{}
	for i, index := range []int{7, 43} {
		q := generationFixtureQuestions(i, i+1)[0]
		q.QuestionIndex, q.Structure = answerIndex(index), nil
		input.awaitingStructure[index] = q
	}
	before := jsonValue(input.awaitingStructure)
	b, err := g.generatePlanned(context.Background(), input, old, []int{1, 7, 32, 38, 42, 43, 46}, 5)
	if err != nil || len(b.questions) != 2 || len(b.awaitingStructure) != 0 || !slices.Equal(b.remaining, []int{1, 32, 38, 42, 46}) ||
		!slices.Equal(b.deferred, []int{1, 32, 38, 42, 46}) {
		t.Fatal("lost reviewed questions or changed quotas", err, b.remaining, b.deferred)
	}
	for i, q := range b.questions {
		if q.ID == "" || q.Structure != nil || completedExample(q) != generationExamples()[1-i] {
			t.Fatalf("restored item %d changed its answer or received unverified annotations", i)
		}
	}
	if before != jsonValue(input.awaitingStructure) {
		t.Fatal("shuffling changed the private drafts")
	}
	for i := range requested {
		want := int32(0)
		if i == 38 || i == 42 || i == 46 {
			want = 1
		}
		if requested[i].Load() != want {
			t.Fatalf("unexpected requests for slot %d", i)
		}
	}
}

func TestSegmentsRepairPreservesCoordinatedSourcesAndSelectionOrder(t *testing.T) {
	const stem = "The match was spectacular, and the local team ___ the final goal, but they missed the chance."
	const segments = `[["subject","The match"],["predicate","was"],["predicative","spectacular"],["other","coordinate_clause",[["connector","and"],["subject","the local team"],["predicate","___"],["object","the final goal"]]],["other","coordinate_clause",[["connector","but"],["subject","they"],["predicate","missed"],["object","the chance"]]]]`
	d := questionDraft{slot: &questionResult{}, contentApproved: true, question: Exercise{Sentence: stem, Options: []string{"could have scored", "could scored", "could have score", "could has scored"}}}
	req := reviewRequestFor([]*questionDraft{&d}, 2)
	items := req.data.(map[string]any)["structureRepairs"].([]structureRepair)
	if len(items) != 1 || items[0].Sentence != stem || strings.Contains(jsonValue(req.data), "could have scored") || !strings.Contains(req.prompt, "segments") {
		t.Fatal("repair changed the source or leaked the answer")
	}
	if err := d.applyReview([]byte(`{"questionIndex":0,"segments":`+segments+`}`), newQuestionSet(nil)); err != nil || validateSentenceStructure(d.slot.question) != nil {
		t.Fatal("coordinated repair failed", err)
	}
	q := Exercise{Sentence: "Choose the correct sentence.", Options: []string{"They work.", "They works.", "They working.", "They to work."}}
	options := []any{}
	for _, text := range q.Options {
		options = append(options, [][]string{{"subject", "They"}, {"predicate", strings.TrimPrefix(text, "They ")}})
	}
	if questionSegments(q, []byte(jsonValue(options[:3]))) != nil {
		t.Fatal("accepted incomplete option annotations")
	}
	selection := questionDraft{slot: &questionResult{}, contentApproved: true, question: q}
	if err := selection.applyReview([]byte(`{"questionIndex":0,"segments":`+jsonValue(options)+`}`), newQuestionSet(nil)); err != nil ||
		validateSentenceStructure(selection.slot.question) != nil || completedExample(selection.slot.question) != "They work." {
		t.Fatal("shuffling lost an option annotation", err)
	}
}

func TestOnlyApprovedContentSurvivesUnavailableAnnotationService(t *testing.T) {
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(503)
	}))
	defer model.Close()
	g := Generator{Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}, Client: model.Client()}
	ep, err := g.endpoint("deepseek")
	if err != nil {
		t.Fatal(err)
	}
	draft := func(index int, approved bool) *questionDraft {
		q := libraryFixture("weekly")
		q.Structure = nil
		return &questionDraft{slot: &questionResult{job: questionJob{scene: plannedScenario{QuestionIndex: index}, lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}}}, question: q, contentApproved: approved}
	}
	approved, duplicate, unchecked := draft(0, true), draft(1, true), draft(2, false)
	g.reviewQuestions(context.Background(), ep, []*questionDraft{approved, duplicate, unchecked}, newQuestionSet(nil), 2)
	if calls.Load() != 1 || approved.slot.question.ID == "" || approved.slot.question.Structure != nil || duplicate.slot.question.ID != "" ||
		duplicate.feedback != duplicateFeedback || unchecked.slot.question.ID != "" || unchecked.slot.err == nil {
		t.Fatal("annotation failure bypassed a required verdict or the final duplicate check")
	}
}
