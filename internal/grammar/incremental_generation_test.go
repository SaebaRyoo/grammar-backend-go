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
	calls := 0
	examples := incrementalExamples()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		var data struct {
			Allocation []RuleAllocation `json:"questionAllocation"`
			Previous   []string         `json:"previousExamplesToAvoid"`
		}
		if err := json.Unmarshal([]byte(body.Messages[1].Content), &data); err != nil {
			t.Fatal(err)
		}
		if calls >= len(plan) {
			t.Error("requested more batches than planned")
			return
		}
		batch := plan[calls]
		if !reflect.DeepEqual(data.Allocation, batch.Allocation) {
			t.Errorf("allocation changed: %+v", data.Allocation)
		}
		if len(data.Previous) != calls*5 {
			t.Errorf("previous examples %d, want %d", len(data.Previous), calls*5)
		}
		qs := []wireQuestion{}
		index := calls * 5
		for _, allocation := range data.Allocation {
			for n := 0; n < allocation.Count; n++ {
				first, rest, _ := strings.Cut(examples[index], " ")
				qs = append(qs, wireQuestion{RuleID: allocation.RuleID, SectionID: map[int]string{2: "2-1", 3: "3-1"}[allocation.RuleID], Sentence: "___ " + rest, Options: []string{first, "incorrect one", "incorrect two", "incorrect three"}, Answer: answerIndex(0), Explanation: "The main clause retains the intended grammatical relationship. 主句保留了要求的语法关系。"})
				index++
			}
		}
		calls++
		writeAI(t, w, qs)
	}))
	defer server.Close()
	g := &Generator{Content: content, Config: Config{DeepSeekKey: "test", DeepSeekBase: server.URL}, Client: server.Client()}
	accepted, err := g.GenerateInitial(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(accepted) != 5 {
		t.Fatalf("initial request generated too much: calls%d questions%d", calls, len(accepted))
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
	if calls != 4 {
		t.Fatalf("expected four batch requests, got %d", calls)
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
	if next, err := g.GenerateNext(context.Background(), input, accepted); err != nil || len(next) != 0 || calls != 4 {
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
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		var data struct {
			Previous []string `json:"previousExamplesToAvoid"`
		}
		if err := json.Unmarshal([]byte(body.Messages[1].Content), &data); err != nil {
			t.Error(err)
			return
		}
		calls++
		if calls == 1 {
			if len(data.Previous) != 0 {
				t.Error("initial request included a saved batch")
			}
			writeAI(t, w, generationFixtureQuestions(0, 5))
			return
		}
		if len(data.Previous) != 5 {
			t.Errorf("lost accepted examples during retry: %d", len(data.Previous))
		}
		if calls == 2 {
			writeAI(t, w, []wireQuestion{})
			return
		}
		writeAI(t, w, generationFixtureQuestions(5, 7))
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
	if len(first) != 5 || len(next) != 2 || calls != 3 {
		t.Fatalf("first%d next%d calls%d", len(first), len(next), calls)
	}
	for _, old := range first {
		for _, fresh := range next {
			if old.ID == fresh.ID {
				t.Fatal("accepted exercise regenerated")
			}
		}
	}
}
