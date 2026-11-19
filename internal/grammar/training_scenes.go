package grammar

import (
	"strings"
	"unicode/utf8"
)

func normalizeSceneSelection(input *TrainingInput) error {
	bad := func(message string) error { return &APIError{Status: 400, Message: message} }
	selected := input.Scenes
	if len(selected) == 0 && input.Scene != "" {
		selected = []string{input.Scene}
	}
	if len(selected) == 0 || len(selected) > 5 {
		return bad("Select between one and five scenarios.")
	}
	seen := map[string]bool{}
	ids := []string{}
	custom := false
	for _, id := range selected {
		switch id {
		case "work", "life", "gaming", "history":
		case "custom":
			custom = true
		default:
			return bad("Choose valid scenarios.")
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	if input.Count < len(ids) {
		return bad("Choose at least one question for each selected scenario.")
	}
	input.Scenes = ids
	input.Scene = ids[0]
	if custom {
		input.CustomScene = strings.TrimSpace(input.CustomScene)
		if utf8.RuneCountInString(input.CustomScene) < 3 || utf8.RuneCountInString(input.CustomScene) > 300 || input.Provider == "bank" {
			return bad("A custom scenario needs a description of 3–300 characters and an AI provider.")
		}
	} else {
		input.CustomScene = ""
	}
	return nil
}
