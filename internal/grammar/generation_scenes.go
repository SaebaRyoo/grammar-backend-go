package grammar

import "strings"

// selectedScenarios preserves selection order for the session-wide rotation.
// An older input contains only Scene and continues to behave as a single topic.
func selectedScenarios(input TrainingInput) []string {
	selected := input.Scenes
	if len(selected) == 0 {
		selected = []string{input.Scene}
	}
	seen := map[string]bool{}
	result := make([]string, 0, len(selected))
	for _, scene := range selected {
		if !seen[scene] {
			seen[scene] = true
			result = append(result, scene)
		}
	}
	return result
}

type plannedScenario struct {
	QuestionIndex int           `json:"questionIndex"`
	Scene         string        `json:"scene"`
	Description   string        `json:"description"`
	RuleID        int           `json:"ruleId,omitempty"`
	Card          *ScenarioCard `json:"card,omitempty"`
}

func scenarioPromptData(input TrainingInput, offset int) (string, []plannedScenario, error) {
	selected := selectedScenarios(input)
	descriptions := make(map[string]string, len(selected))
	all := make([]string, 0, len(selected))
	for _, scene := range selected {
		description := scenarioDescriptions[scene]
		if scene == "custom" {
			description = strings.TrimSpace(input.CustomScene)
			if description == "" {
				return "", nil, generationFailure(400, "Describe the selected custom scenario.")
			}
		} else if description == "" {
			return "", nil, generationFailure(400, "Choose valid scenarios.")
		}
		descriptions[scene] = description
		all = append(all, description)
	}
	plan := make([]plannedScenario, 0, input.Count)
	for index := 0; index < input.Count; index++ {
		scene := selected[(offset+index)%len(selected)]
		item := plannedScenario{QuestionIndex: index, Scene: scene, Description: descriptions[scene]}
		if len(input.scenarioCards) > 0 {
			if offset+index >= len(input.scenarioCards) || index >= len(input.ruleOrder) {
				return "", nil, generationFailure(409, "The saved scenario plan is incomplete.")
			}
			item.Card, item.RuleID = input.scenarioCards[offset+index], input.ruleOrder[index]
			if (item.Card == nil && scene != "custom") || (item.Card != nil && item.Card.Scene != scene) {
				return "", nil, generationFailure(409, "The saved scenario plan does not match the selected topics.")
			}
		}
		plan = append(plan, item)
	}
	return strings.Join(all, "\n"), plan, nil
}
