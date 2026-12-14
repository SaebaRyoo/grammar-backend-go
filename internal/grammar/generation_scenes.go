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
	QuestionIndex int      `json:"questionIndex"`
	Scene         string   `json:"scene"`
	RuleID        int      `json:"ruleId,omitempty"`
	Vocabulary    []string `json:"vocabulary,omitempty"`
}

func scenarioPromptData(input TrainingInput, offset int) (string, []plannedScenario, error) {
	selected := selectedScenarios(input)
	// Include only labels in this batch and the learner's description at
	// most once, even if several exercises share the same custom topic.
	labels := make([]string, 0, min(input.Count, len(selected)))
	plan := make([]plannedScenario, 0, input.Count)
	for index := 0; index < input.Count; index++ {
		scene := selected[(offset+index)%len(selected)]
		if index < len(selected) {
			description := sceneLabel(scene)
			if scene == "custom" {
				description = strings.TrimSpace(input.CustomScene)
				if description == "" {
					return "", nil, generationFailure(400, "Describe the selected custom scenario.")
				}
			} else if description == "" {
				return "", nil, generationFailure(400, "Choose valid scenarios.")
			}
			labels = append(labels, scene+": "+description)
		}
		item := plannedScenario{QuestionIndex: index, Scene: scene}
		if len(input.vocabulary) > 0 {
			if offset+index >= len(input.vocabulary) || index >= len(input.ruleOrder) {
				return "", nil, generationFailure(409, "The saved vocabulary plan is incomplete.")
			}
			unit := input.vocabulary[offset+index]
			if len(unit.Words) == 0 || (scene != "custom" && unit.Scene != vocabularySceneID(scene)) {
				return "", nil, generationFailure(409, "The saved vocabulary does not match the selected scenario.")
			}
			item.Vocabulary, item.RuleID = unit.Words, input.ruleOrder[index]
		}
		plan = append(plan, item)
	}
	return strings.Join(labels, "\n"), plan, nil
}
