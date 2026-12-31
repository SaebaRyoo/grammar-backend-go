package grammar

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func incrementalExamples() []string {
	return []string{
		"Every morning our receptionist checks the appointment list before the first patient arrives at the clinic.",
		"Although cycling saves money on short journeys, many residents still prefer the bus when the weather becomes unpleasant.",
		"The device measures room temperature automatically while its small display shows how much electricity the household consumes.",
		"Local farmers sell their vegetables directly to customers because the market provides a reliable source of income throughout winter.",
		"Students who regularly compare several sources usually develop stronger arguments than those who accept the first explanation they encounter.",
		"Whenever an unexpected error appears on the screen, our technician records the details before restarting the affected application.",
		"The council maintains public gardens so that families without outdoor space can enjoy a quiet place near their homes.",
		"Because the museum closes early on Mondays, visitors often explore the surrounding neighborhood after finishing their guided tour.",
		"A volunteer at the shelter prepares individual meals for the animals that require special care during their recovery.",
		"When demand rises during the holiday season, the delivery company hires additional drivers to prevent delays in remote districts.",
		"Our language tutor encourages learners to explain their opinions clearly even when they cannot remember the most precise expression.",
		"The river flows through several industrial towns before it reaches the broad coastal wetlands that support many endangered birds.",
		"People who share a kitchen sometimes label their food because informal agreements do not always prevent confusion between housemates.",
		"Once the last customer leaves the restaurant, the supervisor checks each table and switches off the lights near the entrance.",
		"Researchers publish their methods alongside the results so that independent teams can assess the reliability of the available evidence.",
		"The mountain railway connects isolated villages that would otherwise depend entirely on a narrow road during the coldest months.",
		"When her team faces a difficult decision, the captain asks every player to describe the options from a different perspective.",
		"Many small businesses advertise through community groups because personal recommendations often attract customers who ignore conventional online promotions.",
		"A professional translator considers the purpose of a document before choosing expressions that sound natural to its intended readers.",
		"While the audience waits for the concert to begin, musicians tune their instruments and review the most demanding passages together.",
	}
}

func TestIncrementalAIGeneratesOnlyOnePlannedBatchAtATime(t *testing.T) {
	input := TrainingInput{RuleIDs: []int{2, 3}, SectionIDs: []string{"2-1", "3-1"}, Scene: "work", Provider: "deepseek", Count: 20, Allocation: []RuleAllocation{{RuleID: 2, Count: 13}, {RuleID: 3, Count: 7}}}
	content := generationFixtureContent()
	content.Rules = append(content.Rules, Rule{ID: 3, Title: "Present Simple questions", Level: "A1", Sections: []Section{{ID: "3-1", Title: "Questions", Text: "Ask about daily routines."}}})
	plan, err := planExerciseBatches(input)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	examples := incrementalExamples()
	server := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := readDraft(t, r)
		calls.Add(1)
		var qs []wireQuestion
		for _, a := range d.ScenarioPlan {
			i := a.QuestionIndex
			rule := plan[i/5].ruleOrder[i%5]
			if a.RuleID != rule || (i >= 5 && len(d.PreviousExamplesToAvoid) != 4) {
				t.Errorf("lost original plan or prior examples at %d", i)
			}
			first, rest, _ := strings.Cut(examples[i], " ")
			q := generationFixtureQuestions(0, 1)[0]
			q.RuleID, q.SectionID, q.QuestionIndex = rule, a.SectionID, answerIndex(i)
			q.Sentence, q.Options[0] = "___ "+rest, first
			qs = append(qs, q)
		}
		writeAI(t, w, qs)
	}))
	defer server.Close()
	g := &Generator{Content: content, Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
	accepted, err := g.GenerateInitial(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || len(accepted) != 5 {
		t.Fatalf("initial request generated too much: calls%d questions%d", calls.Load(), len(accepted))
	}
	for len(accepted) < input.Count {
		next, err := g.GenerateNext(context.Background(), input, accepted)
		if err != nil {
			t.Fatal(err)
		}
		if len(next) != 5 {
			t.Fatalf("batch size%d", len(next))
		}
		accepted = append(accepted, next...)
	}
	if calls.Load() != 8 {
		t.Fatalf("expected two draft requests per window, got %d", calls.Load())
	}
	counts := map[int]int{}
	ids := map[string]bool{}
	for _, q := range accepted {
		counts[q.RuleID]++
		if ids[q.ID] {
			t.Fatal("reused exercise ID")
		}
		ids[q.ID] = true
	}
	if counts[2] != 13 || counts[3] != 7 {
		t.Fatalf("lost global quota: %v", counts)
	}
	if next, err := g.GenerateNext(context.Background(), input, accepted); err != nil || len(next) != 0 || calls.Load() != 8 {
		t.Fatalf("completed plan generated again: %v", err)
	}
}

func TestIncrementalGenerationRejectsCorruptOrChangedPrefixesBeforeAI(t *testing.T) {
	g := Generator{Content: generationFixtureContent()}
	input := generationFixtureInput()
	input.Count = 7
	partial := []Exercise{{RuleID: 2}, {RuleID: 2}, {RuleID: 2}}
	if _, err := g.GenerateNext(context.Background(), input, partial); err == nil {
		t.Fatal("accepted incomplete saved batch")
	}
	wrong := []Exercise{{RuleID: 2}, {RuleID: 2}, {RuleID: 2}, {RuleID: 2}, {RuleID: 99}}
	if _, err := g.GenerateNext(context.Background(), input, wrong); err == nil {
		t.Fatal("accepted changed grammar allocation")
	}
	over := make([]Exercise, 8)
	if _, err := g.GenerateNext(context.Background(), input, over); err == nil {
		t.Fatal("accepted overlong prefix")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.GenerateInitial(ctx, input); err != context.Canceled {
		t.Fatalf("ignored canceled request: %v", err)
	}
}

func TestIncrementalNextRetriesOnlyThePendingShortBatch(t *testing.T) {
	input := generationFixtureInput()
	input.Count = 7
	var calls atomic.Int32
	var retry atomic.Bool
	server := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := readDraft(t, r)
		i := d.ScenarioPlan[0].QuestionIndex
		calls.Add(1)
		if i >= 5 && len(d.PreviousExamplesToAvoid) != 4 {
			t.Error("lost accepted questions on refill")
		}
		if i == 5 && !retry.Swap(true) {
			writeAI(t, w, nil)
			return
		}
		writeAI(t, w, d.fixture())
	}))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
	first, err := g.GenerateInitial(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	next, err := g.GenerateNext(context.Background(), input, first)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 5 || len(next) != 2 || calls.Load() != 4 {
		t.Fatalf("first%d next%d calls%d", len(first), len(next), calls.Load())
	}
	for _, old := range first {
		for _, fresh := range next {
			if old.ID == fresh.ID {
				t.Fatal("accepted exercise regenerated")
			}
		}
	}
}
