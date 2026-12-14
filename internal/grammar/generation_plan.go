package grammar

import (
	"fmt"
	"math"
	"sort"
)

func uniqueRuleIDs(ids []int) ([]int, error) {
	seen := map[int]bool{}
	result := []int{}
	for _, id := range ids {
		if id < 1 {
			return nil, fmt.Errorf("choose valid grammar rule IDs")
		}
		if !seen[id] {
			seen[id] = true
			result = append(result, id)
		}
	}
	return result, nil
}
func practiceWeight(stat *RuleAccuracy) float64 {
	if stat == nil {
		return 3
	}
	correct := stat.History.Correct + stat.Today.Correct
	total := stat.History.Total + stat.Today.Total
	return 1 + 4*(1-float64(correct+2)/float64(total+4))
}
func statsByRule(stats []RuleAccuracy) map[int]*RuleAccuracy {
	result := map[int]*RuleAccuracy{}
	for i := range stats {
		result[stats[i].RuleID] = &stats[i]
	}
	return result
}
func RecommendTrainingCount(ids []int, stats []RuleAccuracy) int {
	ids, err := uniqueRuleIDs(ids)
	if err != nil || len(ids) == 0 {
		return 0
	}
	byRule := statsByRule(stats)
	n := 0.0
	for _, id := range ids {
		n += practiceWeight(byRule[id])
	}
	return min(50, max(3, len(ids), int(math.Floor(n+0.5))))
}
func AllocateTrainingQuestions(ids []int, count int, stats []RuleAccuracy) ([]RuleAllocation, error) {
	ids, err := uniqueRuleIDs(ids)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 || count < max(3, len(ids)) || count > 50 {
		return nil, fmt.Errorf("choose 3–50 questions and at least one question for each selected rule")
	}
	byRule := statsByRule(stats)
	weights := make([]float64, len(ids))
	total := 0.0
	for i, id := range ids {
		weights[i] = practiceWeight(byRule[id])
		total += weights[i]
	}
	allocations := make([]RuleAllocation, len(ids))
	fractions := make([]float64, len(ids))
	order := make([]int, len(ids))
	assigned := 0
	for i, id := range ids {
		share := float64(count-len(ids)) * weights[i] / total
		floor := int(math.Floor(share))
		allocations[i] = RuleAllocation{RuleID: id, Count: 1 + floor}
		fractions[i] = share - float64(floor)
		order[i] = i
		assigned += 1 + floor
	}
	sort.SliceStable(order, func(i, j int) bool { return fractions[order[i]] > fractions[order[j]] })
	for i := 0; i < count-assigned; i++ {
		allocations[order[i]].Count++
	}
	return allocations, nil
}
func planQuestionOrder(input TrainingInput) ([]int, error) {
	allocation := input.Allocation
	if len(allocation) == 0 {
		var err error
		allocation, err = AllocateTrainingQuestions(input.RuleIDs, input.Count, nil)
		if err != nil {
			return nil, err
		}
	}
	allowed := map[int]bool{}
	for _, id := range input.RuleIDs {
		allowed[id] = true
	}
	seen := map[int]bool{}
	total := 0
	for _, item := range allocation {
		if item.Count < 1 || !allowed[item.RuleID] || seen[item.RuleID] {
			return nil, fmt.Errorf("invalid rule question allocation")
		}
		seen[item.RuleID] = true
		total += item.Count
	}
	if total != input.Count || len(seen) != len(allowed) {
		return nil, fmt.Errorf("invalid rule question allocation")
	}
	schedule := []int{}
	for round := 0; len(schedule) < total; round++ {
		for _, item := range allocation {
			if round < item.Count {
				schedule = append(schedule, item.RuleID)
			}
		}
	}
	return schedule, nil
}

func planExerciseBatches(input TrainingInput) ([]TrainingInput, error) {
	schedule, err := planQuestionOrder(input)
	if err != nil {
		return nil, err
	}
	total := len(schedule)
	batches := []TrainingInput{}
	for offset := 0; offset < total; offset += 5 {
		slice := schedule[offset:min(total, offset+5)]
		batch := input
		batch.Count = len(slice)
		batch.ruleOrder = slice
		batch.RuleIDs = []int{}
		batch.Allocation = []RuleAllocation{}
		counts := map[int]int{}
		for _, id := range slice {
			if counts[id] == 0 {
				batch.RuleIDs = append(batch.RuleIDs, id)
			}
			counts[id]++
		}
		for _, id := range batch.RuleIDs {
			batch.Allocation = append(batch.Allocation, RuleAllocation{RuleID: id, Count: counts[id]})
		}
		batches = append(batches, batch)
	}
	return batches, nil
}
