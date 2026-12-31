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

func TestMultipleReadableCandidatesYieldOneReviewedFourChoiceQuestion(t *testing.T) {
	// Two extra choices are acceptable or uncertain in each pool. None is
	// allowed to be a distractor in the published question.
	type sample struct {
		rule                          int
		section, stem, note, segments string
		options, verdicts             []string
		key                           int
	}
	cases := []sample{
		{19, "19-1", "The guide ___ check our tickets before boarding.", "Use has to with a singular subject and a base verb. 单数主语后用 has to 加动词原形。",
			`[["subject","The guide"],["predicate","___ check"],["object","our tickets"],["adverbial","before boarding."]]`,
			[]string{"must", "has", "must to", "having to", "has to", "should"},
			[]string{"valid", "invalid", "invalid", "invalid", "valid", "uncertain"}, 4},
		{26, "26-2", "We changed our family holiday plans ___ the ferry was cancelled.", "Because introduces the reason as a clause. because 后用完整从句说明原因。",
			`[["subject","We"],["predicate","changed"],["object","our family holiday plans"],["adverbial","adverbial_clause",[["connector","___"],["subject","the ferry"],["predicate","was cancelled."]]]]`,
			[]string{"because", "and", "since", "despite", "because of", "due to"},
			[]string{"valid", "valid", "valid", "invalid", "invalid", "invalid"}, 0},
		{24, "24-1", "We ___ the earlier train.", "Could have caught uses a past participle to describe a lost opportunity. could have 后接过去分词。",
			`[["subject","We"],["predicate","___"],["object","the earlier train."]]`,
			[]string{"should have caught", "could had caught", "must have caught", "could have catch", "could has caught", "could have caught"},
			[]string{"valid", "invalid", "valid", "invalid", "invalid", "valid"}, 5},
	}
	var drafts, audits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Messages) != 2 {
			t.Error("bad request")
			return
		}
		raw := body.Messages[1].Content
		if body.Messages[0].Content == questionReviewPrompt {
			audits.Add(1)
			var payload struct{ Questions []reviewQuestion }
			if json.Unmarshal([]byte(raw), &payload) != nil || len(payload.Questions) != 3 ||
				strings.Contains(raw, `"answer"`) || strings.Contains(raw, `"segments"`) || strings.Contains(raw, `"structureIssue"`) || strings.Contains(raw, `"structureGuide"`) {
				t.Error("content review leaked a key or mixed annotation work")
				return
			}
			var reports []questionReview
			for _, question := range payload.Questions {
				c := cases[question.Index]
				if len(question.Options) != 6 {
					t.Error("reviewer missed candidates")
					return
				}
				for i, option := range question.Options {
					if option.Index != i || option.Sentence != strings.Replace(c.stem, "___", c.options[i], 1) {
						t.Error("incorrect completion", option)
					}
				}
				reports = append(reports, questionReview{Index: answerIndex(question.Index), Verdicts: c.verdicts, ExplainedOption: answerIndex(c.key), LessonMatches: boolPointer(true), ExplanationConsistent: boolPointer(true)})
			}
			slices.Reverse(reports)
			writeReviewAI(t, w, reports)
			return
		}
		if drafts.Add(1) != 1 {
			t.Error("unexpected extra request")
			w.WriteHeader(500)
			return
		}
		input := parseDraft(t, raw)
		var qs []any
		for _, a := range input.ScenarioPlan {
			c := cases[a.QuestionIndex]
			qs = append(qs, map[string]any{"questionIndex": a.QuestionIndex, "ruleId": c.rule, "sectionId": c.section, "sentence": c.stem, "options": c.options, "answer": c.key, "explanation": c.note, "segments": json.RawMessage(c.segments)})
		}
		content, _ := json.Marshal(map[string]any{"questions": qs})
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": string(content)}}}})
	}))
	defer server.Close()
	content := &Content{}
	input := TrainingInput{Count: 3, Scene: "travel", Provider: "deepseek"}
	for _, c := range cases {
		content.Rules = append(content.Rules, Rule{ID: c.rule, Level: "B1", Sections: []Section{{ID: c.section}}})
		input.RuleIDs = append(input.RuleIDs, c.rule)
	}
	g := Generator{Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Content: content, Client: server.Client()}
	questions, err := g.GenerateInitial(context.Background(), input)
	if err != nil || len(questions) != 3 || drafts.Load() != 1 || audits.Load() != 1 {
		t.Fatalf("got %d questions in %d+%d calls: %v", len(questions), drafts.Load(), audits.Load(), err)
	}
	for i, q := range questions {
		c := cases[i]
		if len(q.Options) != 4 || q.Options[q.Answer] != c.options[c.key] || q.Sentence != c.stem || q.Explanation != c.note || validateSentenceStructure(q) != nil {
			t.Fatal("lost the key, four options, wording, explanation or structure", q)
		}
		for j, option := range q.Options {
			idx := slices.Index(c.options, option)
			if idx < 0 || (j != q.Answer && c.verdicts[idx] != "invalid") {
				t.Fatal("ambiguous or unaudited distractor", option)
			}
		}
	}
}

func TestCandidatePoolRejectsUnsafeCombinations(t *testing.T) {
	q := Exercise{Sentence: "The guide ___ check our tickets.", Answer: 4, Options: []string{"must", "has", "must to", "having to", "has to", "should"}}
	for name, change := range map[string]func(*questionReview){
		"missing verdict":          func(r *questionReview) { r.Verdicts = r.Verdicts[:5] },
		"unknown verdict":          func(r *questionReview) { r.Verdicts[2] = "maybe" },
		"two clear errors":         func(r *questionReview) { r.Verdicts[2] = "uncertain" },
		"author uncertain":         func(r *questionReview) { r.Verdicts[4] = "uncertain" },
		"author wrong":             func(r *questionReview) { r.Verdicts[4] = "invalid" },
		"explains alternative":     func(r *questionReview) { r.ExplainedOption = answerIndex(0) },
		"no explanation link":      func(r *questionReview) { r.ExplainedOption = nil },
		"inconsistent explanation": func(r *questionReview) { r.ExplanationConsistent = boolPointer(false) },
		"wrong lesson":             func(r *questionReview) { r.LessonMatches = boolPointer(false) },
	} {
		t.Run(name, func(t *testing.T) {
			r := reviewFixture(0, 0)
			r.Verdicts = append(r.Verdicts, "valid", "uncertain")
			r.ExplainedOption = answerIndex(4)
			change(&r)
			if reason, err := r.validate(q, 0); reason == "" && err == nil {
				t.Fatal("unsafe result was accepted")
			}
		})
	}
	job := questionJob{lesson: generationRule{RuleID: 19, Sections: []generationSection{{SectionID: "19-1"}}}}
	q.RuleID, q.SectionID, q.Explanation = 19, "19-1", "Use has to before a base verb."
	raw := asDraft(q, 0)
	if _, err := job.validate(raw); err == nil {
		t.Fatal("six choices escaped the private draft path")
	}
	raw.Sentence = "Choose the correct sentence."
	if _, err := job.validateOptions(raw, true); err == nil {
		t.Fatal("whole-sentence annotations cannot be subsetted")
	}
}

func TestSegmentsRestoreOnlyExactSourceAndValidClauses(t *testing.T) {
	source := "Zoë ___ when it rains."
	segments := `[["subject","Zoë"],["predicate","___"],["adverbial","adverbial_clause",[["connector","when"],["subject","it"],["predicate","rains"]]]]`
	prepare := func(raw string) error {
		q := Exercise{Sentence: source, Structure: structureFromSegments(source, []byte(raw))}
		return prepareQuestionStructure(&q)
	}
	if err := prepare(segments); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(segments, "___", "left", 1),
		strings.Replace(segments, "adverbial_clause", "noun_phrase", 1),
		strings.Replace(segments, "rains", "snows", 1),
		strings.Replace(segments, "predicate", "answer", 1),
		strings.Replace(segments, `["predicate","___"]`, `["predicate","__"],["predicate","_"]`, 1),
		`[["subject","Zoë"],["predicate","___"],["adverbial","adverbial_clause",[]]]`,
		`[[42],null]`,
	} {
		if prepare(bad) == nil {
			t.Fatal("invalid annotation accepted", bad)
		}
	}
}

func TestRepairAcceptsOnlyUnambiguousLocalClauseNumbersAndMatchingText(t *testing.T) {
	q := Exercise{Sentence: "She ___ when it rains."}
	raw := `{"sentence":[{"role":"subject","end":1,"text":"She"},{"role":"predicate","end":2},{"role":"adverbial","kind":"adverbial_clause","end":5,"children":[{"role":"connector","end":1,"text":"when"},{"role":"subject","end":2},{"role":"predicate","end":3}]}]}`
	var err error
	q.Structure, err = restoreStructure(q, []byte(raw))
	if err != nil || prepareQuestionStructure(&q) != nil || q.Structure.Sentence[2].Children[2].Text != "rains." {
		t.Fatal("failed to recover exact clause", err)
	}
	for _, bad := range []string{
		strings.Replace(raw, "when", "while", 1),
		strings.Replace(raw, `"end":3`, `"end":4`, 1),
		strings.Replace(raw, `"end":1,"text":"when"`, `"end":0,"text":"when"`, 1),
	} {
		if _, err := restoreStructure(q, []byte(bad)); err == nil {
			t.Fatal("incomplete or conflicting clause accepted", bad)
		}
	}
}

func TestResumeRequiresOriginalSlotAndUnseenMatchingExample(t *testing.T) {
	lesson := generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}
	slot := questionResult{job: questionJob{lesson: lesson, scene: plannedScenario{QuestionIndex: 3, Scene: "work", Vocabulary: []string{"report"}}}}
	q := libraryFixture("weekly")
	q.Structure = nil
	saved := asDraft(q, 3)
	set := newQuestionSet(nil)
	if !slot.restoreApproved(saved, set) || slot.question.Structure != nil || completedExample(slot.question) != completedExample(q) {
		t.Fatal("lost compatible draft")
	}
	for _, change := range []func(*wireQuestion){
		func(w *wireQuestion) { w.QuestionIndex = answerIndex(1) },
		func(w *wireQuestion) { w.SectionID = "2-2" },
		func(w *wireQuestion) { w.Options = append(w.Options, "extra") },
		func(w *wireQuestion) { w.Sentence = "Each day, our team ___ the balance." },
		func(w *wireQuestion) { w.Structure = fixtureStructure(w.Sentence) },
	} {
		stale := saved
		change(&stale)
		if slot.restoreApproved(stale, newQuestionSet(nil)) {
			t.Fatal("stale or unfiltered checkpoint was reusable")
		}
	}
	if slot.restoreApproved(saved, newQuestionSet([]Exercise{q})) {
		t.Fatal("duplicate escaped on resume")
	}
}

func TestCandidatePoolRejectsIncompleteVerdictsAndCommitsOnlyAfterReview(t *testing.T) {
	slot := &questionResult{job: questionJob{scene: plannedScenario{QuestionIndex: 1}, lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}}}
	q := libraryFixture("weekly")
	q.Options = append(q.Options, "could check", "may check")
	set := newQuestionSet(nil)
	raw, _ := json.Marshal(asDraft(q, 1))
	d := slot.decodeDraft(raw, set)
	if d == nil || d.feedback != "" {
		t.Fatal("candidate draft failed before review")
	}
	report := reviewFixture(1, 0)
	report.ExplainedOption = answerIndex(0)
	short, _ := json.Marshal(report)
	if d.applyReview(short, set) == nil || d.contentApproved || slot.question.ID != "" {
		t.Fatal("incomplete review approved six candidates")
	}
	report.Verdicts = append(report.Verdicts, "valid", "valid")
	complete, _ := json.Marshal(report)
	if err := d.applyReview(complete, set); err != nil || len(slot.question.Options) != 4 || slot.question.Options[slot.question.Answer] != "checks" {
		t.Fatal("complete review failed", err)
	}
	if d := slot.decodeDraft(raw, set); d == nil || d.feedback != duplicateFeedback {
		t.Fatal("success did not commit diversity check")
	}
}

func TestDuplicateReservesNeverMoveTheKeyToAnAlternative(t *testing.T) {
	slot := &questionResult{job: questionJob{scene: plannedScenario{QuestionIndex: 0}, lesson: generationRule{RuleID: 2, Sections: []generationSection{{SectionID: "2-1"}}}}}
	q := generationFixtureQuestions(0, 1)[0]
	q.Sentence = "___ share resources before every raid."
	q.Options = []string{"guild  LEADERS", "Guild leader", "The leader", "Guild leaders", "The leader", "A leader"}
	q.Answer = answerIndex(3)
	raw, _ := json.Marshal(q)
	d := slot.decodeDraft(raw, newQuestionSet(nil))
	if d == nil || d.question.Answer != 2 || !slices.Equal(d.question.Options, []string{"Guild leader", "The leader", "Guild leaders", "A leader"}) {
		t.Fatal("lost the exact keyed alternative during deduplication")
	}
	q.Options[5] = "Guild leader"
	raw, _ = json.Marshal(q)
	if slot.decodeDraft(raw, newQuestionSet(nil)) != nil {
		t.Fatal("pool with fewer than four distinct candidates accepted")
	}
}

func TestWholeWindowWithInvalidAnnotationsStillDeliversOnlyReviewedOptions(t *testing.T) {
	var drafts, audits, repairs atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Messages) != 2 {
			t.Error("invalid request")
			return
		}
		raw := body.Messages[1].Content
		switch body.Messages[0].Content {
		case questionReviewPrompt:
			audits.Add(1)
			var input struct{ Questions []reviewQuestion }
			if err := json.Unmarshal([]byte(raw), &input); err != nil {
				t.Error(err)
			}
			var reviews []questionReview
			for _, item := range input.Questions {
				report := reviewFixture(item.Index, 0)
				report.Verdicts = append(report.Verdicts, "valid", "uncertain")
				report.ExplainedOption = answerIndex(0)
				reviews = append(reviews, report)
			}
			writeReviewAI(t, w, reviews)
		case structureRepairPrompt:
			repairs.Add(1)
			var data struct{ StructureRepairs []structureRepair }
			if err := json.Unmarshal([]byte(raw), &data); err != nil {
				t.Error(err)
			}
			var reviews []questionReview
			for _, item := range data.StructureRepairs {
				reviews = append(reviews, questionReview{Index: answerIndex(item.Index), Structure: fixtureStructure("Wrong text.")})
			}
			writeReviewAI(t, w, reviews)
		default:
			drafts.Add(1)
			qs := parseDraft(t, raw).fixture()
			for i := range qs {
				qs[i].Options = append(qs[i].Options, "also valid", "uncertain choice")
				qs[i].Structure = &SentenceStructure{}
			}
			writeAI(t, w, qs)
		}
	}))
	defer model.Close()
	g := Generator{Content: generationFixtureContent(), Client: model.Client(), Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}}
	input := generationFixtureInput()
	input.Count = 5
	b, err := g.generatePlanned(context.Background(), input, nil, nil, 5)
	if err != nil || len(b.questions) != 5 || len(b.remaining) != 0 || len(b.deferred) != 0 || len(b.awaitingStructure) != 0 ||
		drafts.Load() != 2 || audits.Load() != 2 || repairs.Load() != 2 {
		t.Fatalf("unexpected redraft or pause: %v, %d questions, calls %d/%d/%d", err, len(b.questions), drafts.Load(), audits.Load(), repairs.Load())
	}
	for i, q := range b.questions {
		if q.Structure != nil || len(q.Options) != 4 || completedExample(q) != generationExamples()[i] ||
			slices.Contains(q.Options, "also valid") || slices.Contains(q.Options, "uncertain choice") {
			t.Fatalf("question %d leaked a rejected option or invalid structure", i)
		}
	}
}
