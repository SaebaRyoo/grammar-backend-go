package grammar

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ScenarioCard supplies a communicative setting for one AI exercise.
type ScenarioCard struct {
	ID       string   `json:"id"`
	Category string   `json:"category"`
	Scene    string   `json:"scene"`
	TitleZh  string   `json:"titleZh"`
	TitleEn  string   `json:"titleEn"`
	Roles    string   `json:"roles"`
	Place    string   `json:"place"`
	Goal     string   `json:"goal"`
	Obstacle string   `json:"obstacle"`
	Register string   `json:"register"`
	Grammar  []string `json:"grammar"`
}

var scenarioCategoryTitles = map[string]struct{ zh, en string }{
	"home":          {"家庭与日常生活", "Home and family"},
	"school":        {"校园与学习", "School and study"},
	"work":          {"职场与办公", "Work and office life"},
	"shopping":      {"购物与消费", "Shopping and purchases"},
	"hospitality":   {"餐饮与住宿", "Dining and accommodation"},
	"transport":     {"交通与出行", "Transport and commuting"},
	"health":        {"医疗与健康", "Health and care"},
	"housing":       {"租房、物业与维修", "Housing and repairs"},
	"finance":       {"银行、保险与法律", "Banking, insurance and law"},
	"digital":       {"网络、社交与媒体", "Online life and media"},
	"travel":        {"旅行与跨文化", "Travel and cultures"},
	"public":        {"应急与公共服务", "Emergencies and public services"},
	"relationships": {"情感、关系与冲突", "Relationships and disagreements"},
	"leisure":       {"娱乐、运动与兴趣", "Leisure, sport and hobbies"},
	"community":     {"社区、环保与志愿活动", "Community and volunteering"},
	"gaming":        {"游戏与协作", "Gaming and teamwork"},
	"history":       {"历史与社会变迁", "History and social change"},
}

func loadScenarioCards(root string) ([]ScenarioCard, error) {
	raw, err := os.ReadFile(filepath.Join(root, "data", "scenario-cards.json"))
	if err != nil {
		return nil, err
	}
	var cards []ScenarioCard
	if err := json.Unmarshal(raw, &cards); err != nil {
		return nil, fmt.Errorf("scenario-cards.json: %w", err)
	}
	if len(cards) == 0 {
		return nil, fmt.Errorf("scenario-cards.json contains no cards")
	}
	ids := make(map[string]bool, len(cards))
	for i, card := range cards {
		if ids[card.ID] {
			return nil, fmt.Errorf("duplicate scenario card %q", card.ID)
		}
		ids[card.ID] = true
		if _, ok := scenarioDescriptions[card.Scene]; !ok {
			return nil, fmt.Errorf("unknown parent scene %q on card %q", card.Scene, card.ID)
		}
		if _, ok := scenarioCategoryTitles[card.Category]; !ok {
			return nil, fmt.Errorf("unknown category %q on card %q", card.Category, card.ID)
		}
		if len(card.Grammar) < 1 || len(card.Grammar) > 2 {
			return nil, fmt.Errorf("scenario card %q needs one or two grammar tags", card.ID)
		}
		fields := []string{card.ID, card.TitleZh, card.TitleEn, card.Roles, card.Place, card.Goal, card.Obstacle, card.Register}
		for _, value := range append(fields, card.Grammar...) {
			if strings.TrimSpace(value) == "" {
				return nil, fmt.Errorf("missing detail on scenario card %d (%q)", i+1, card.ID)
			}
		}
	}
	return cards, nil
}

type scenarioCategory struct {
	ID        string `json:"id"`
	Scene     string `json:"scene"`
	TitleZh   string `json:"titleZh"`
	TitleEn   string `json:"titleEn"`
	ExampleZh string `json:"exampleZh"`
	ExampleEn string `json:"exampleEn"`
}

func scenarioCategories(cards []ScenarioCard) []scenarioCategory {
	result := make([]scenarioCategory, 0, len(scenarioCategoryTitles))
	seen := make(map[[2]string]bool)
	for _, card := range cards {
		key := [2]string{card.Scene, card.Category}
		if seen[key] {
			continue
		}
		seen[key] = true
		title := scenarioCategoryTitles[card.Category]
		result = append(result, scenarioCategory{card.Category, card.Scene, title.zh, title.en, card.TitleZh, card.TitleEn})
	}
	return result
}

func validateScenarioCategories(input *TrainingInput, cards []ScenarioCard) error {
	if len(input.ScenarioCategories) == 0 {
		return nil
	}
	if input.Provider == "bank" {
		return &APIError{Status: 400, Message: "Choose an AI provider to use scenario categories."}
	}
	selectedScenes := map[string]bool{}
	for _, scene := range input.Scenes {
		selectedScenes[scene] = true
	}
	available := map[string]bool{}
	for _, card := range cards {
		if selectedScenes[card.Scene] {
			available[card.Category] = true
		}
	}
	seen := map[string]bool{}
	categories := make([]string, 0, len(available))
	for _, id := range input.ScenarioCategories {
		if !available[id] {
			return &APIError{Status: 400, Message: "Choose categories that belong to the selected scenarios."}
		}
		if !seen[id] {
			categories = append(categories, id)
			seen[id] = true
		}
	}
	input.ScenarioCategories = categories
	return nil
}
