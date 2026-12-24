package grammar

import "testing"

func TestAdaptivePlanAndBatchCoverage(t *testing.T) {
	stats := []RuleAccuracy{{RuleID: 1, History: Accuracy{Correct: 100, Total: 100}}, {RuleID: 2, History: Accuracy{Correct: 0, Total: 100}}}
	if RecommendTrainingCount([]int{1, 2, 3}, nil) != 9 {
		t.Fatal("neutral recommendation")
	}
	plan, err := AllocateTrainingQuestions([]int{1, 2, 3}, 15, stats)
	if err != nil {
		t.Fatal(err)
	}
	if plan[1].Count <= plan[2].Count || plan[2].Count <= plan[0].Count || plan[0].Count < 1 {
		t.Fatalf("weights %+v", plan)
	}
	for n := 1; n <= 33; n++ {
		ids := []int{}
		for i := 1; i <= n; i++ {
			ids = append(ids, i)
		}
		for count := max(3, n); count <= 50; count++ {
			allocation, err := AllocateTrainingQuestions(ids, count, stats)
			if err != nil {
				t.Fatal(err)
			}
			sum := 0
			for _, a := range allocation {
				if a.Count < 1 {
					t.Fatal("rule omitted")
				}
				sum += a.Count
			}
			if sum != count {
				t.Fatal("wrong total")
			}
			batches, err := planExerciseBatches(TrainingInput{RuleIDs: ids, Count: count, Allocation: allocation})
			if err != nil {
				t.Fatal(err)
			}
			quota := map[int]int{}
			for _, b := range batches {
				if b.Count > 5 {
					t.Fatal("oversized batch")
				}
				for _, a := range b.Allocation {
					quota[a.RuleID] += a.Count
				}
			}
			for _, a := range allocation {
				if quota[a.RuleID] != a.Count {
					t.Fatal("batch quota changed")
				}
			}
		}
	}
	if _, err = AllocateTrainingQuestions([]int{1, 2, 3, 4}, 3, nil); err == nil {
		t.Fatal("omitted rules accepted")
	}
}
func TestExerciseDiversityRejectsNameSwaps(t *testing.T) {
	duplicate := []Exercise{}
	for _, name := range []string{"Alex", "Jamie", "Morgan"} {
		duplicate = append(duplicate, Exercise{Sentence: "The player named " + name + " ___ every evening.", Options: []string{"plays"}, Answer: 0})
	}
	if err := assertExerciseDiversity(duplicate); err == nil {
		t.Fatal("name swap accepted")
	}
}
