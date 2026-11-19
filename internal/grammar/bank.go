package grammar

import (
	"fmt"
	"math/rand/v2"
)

type BankTemplate struct {
	Sentence    string   `json:"sentence"`
	Correct     string   `json:"correct"`
	Wrong       []string `json:"wrong"`
	Explanation string   `json:"explanation"`
}

func (g *Generator) generateBank(input TrainingInput) ([]Exercise, error) {
	if g.Content == nil || len(g.Bank) == 0 {
		return nil, generationFailure(503, "The question bank is not available.")
	}
	allocation := input.Allocation
	if len(allocation) == 0 {
		var err error
		allocation, err = AllocateTrainingQuestions(input.RuleIDs, input.Count, nil)
		if err != nil {
			return nil, generationFailure(400, err.Error())
		}
	}
	counts := map[int]int{}
	for _, a := range allocation {
		counts[a.RuleID] = a.Count
	}
	schedule := []int{}
	for round := 0; len(schedule) < input.Count; round++ {
		added := false
		for _, id := range input.RuleIDs {
			if round < counts[id] {
				schedule = append(schedule, id)
				added = true
			}
		}
		if !added {
			break
		}
	}
	if len(schedule) != input.Count {
		return nil, generationFailure(400, "Invalid rule question allocation.")
	}
	scenes := selectedScenarios(input)
	for _, scene := range scenes {
		if scene == "custom" || g.Bank[scene] == nil {
			return nil, generationFailure(400, "The question bank supports only the selected built-in scenarios; choose AI for a custom scenario.")
		}
	}
	sections := map[int][]string{}
	for _, rule := range g.Content.Rules {
		selected := selectedSections(input, rule)
		for _, section := range selected {
			sections[rule.ID] = append(sections[rule.ID], section.SectionID)
		}
	}
	used := map[string]bool{}
	rounds := map[int]int{}
	questions := make([]Exercise, 0, input.Count)
	for position, id := range schedule {
		scene := scenes[position%len(scenes)]
		eligible := g.Bank[scene][id]
		if len(eligible) == 0 || len(sections[id]) == 0 {
			return nil, generationFailure(400, "Select at least one supported lesson section per rule.")
		}
		round := rounds[id]
		rounds[id]++
		var template *BankTemplate
		for i := 0; i < len(eligible); i++ {
			index := (round + i) % len(eligible)
			candidate := &eligible[index]
			key := candidate.Sentence + "\x00" + candidate.Correct
			if !used[key] {
				template = candidate
				used[key] = true
				break
			}
		}
		if template == nil {
			return nil, generationFailure(503, fmt.Sprintf("Not enough distinct question bank exercises for rule %d.", id))
		}
		if len(template.Wrong) != 3 {
			return nil, generationFailure(503, "The question bank has an invalid option set.")
		}
		options := append([]string{template.Correct}, template.Wrong...)
		rand.Shuffle(len(options), func(i, j int) { options[i], options[j] = options[j], options[i] })
		answer := 0
		for i, option := range options {
			if option == template.Correct {
				answer = i
				break
			}
		}
		questions = append(questions, Exercise{ID: NewID(), RuleID: id, SectionID: sections[id][round%len(sections[id])], Sentence: template.Sentence, Options: options, Answer: answer, Explanation: template.Explanation})
	}
	return questions, nil
}
