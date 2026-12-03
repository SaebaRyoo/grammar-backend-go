package grammar

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestPublicScenarioCatalogAndTrainingFilters(t *testing.T) {
	cfg := Config{DataRoot: "../.."}
	g, err := LoadGenerator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := NewServer(cfg, nil, g).Handler()
	for _, prefix := range []string{"/api", "/api/v1"} {
		response := routerCall(h, "GET", prefix+"/scenario-categories", "", "")
		var data struct{ Categories []scenarioCategory }
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &data) != nil {
			t.Fatalf("%s catalog: %s", prefix, response.Body.String())
		}
		labels := make(map[string]bool)
		pairs := make(map[[2]string]bool)
		for _, category := range data.Categories {
			key := [2]string{category.Scene, category.ID}
			if pairs[key] {
				t.Fatalf("duplicate choice %v", key)
			}
			pairs[key], labels[category.ID] = true, true
			if category.ExampleZh == "" || category.ExampleEn == "" || category.TitleZh == "" || category.TitleEn == "" {
				t.Fatalf("missing localized label or preview for %s", category.ID)
			}
		}
		for id := range scenarioCategoryTitles {
			if !labels[id] {
				t.Fatalf("missing catalog entry for %s", id)
			}
		}
	}
	for _, test := range []struct{ provider, scene, category string }{
		{"bank", "life", "shopping"},
		{"deepseek", "work", "shopping"},
		{"openai", "life", "unknown"},
	} {
		payload, _ := json.Marshal(TrainingInput{
			RuleIDs: []int{2}, Count: 3, Scene: test.scene, Provider: test.provider, ScenarioCategories: []string{test.category},
		})
		req := httptest.NewRequest("POST", "/api/training", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		if response.Code != 400 {
			t.Fatalf("invalid training filter %+v returned %d", test, response.Code)
		}
	}
	input := TrainingInput{Scenes: []string{"work", "life"}, Provider: "deepseek", ScenarioCategories: []string{"shopping", "transport", "shopping"}}
	if err := validateScenarioCategories(&input, g.ScenarioCards); err != nil || !slices.Equal(input.ScenarioCategories, []string{"shopping", "transport"}) {
		t.Fatalf("valid mixed scenarios: %v, %v", input.ScenarioCategories, err)
	}
}

func TestRealLifeCardPoolDiversifiesBroadAndNarrowPractice(t *testing.T) {
	g, err := LoadGenerator(Config{DataRoot: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	categories := map[string]bool{}
	shoppingCards := 0
	for _, card := range g.ScenarioCards {
		if card.Scene == "life" {
			categories[card.Category] = true
			if card.Category == "shopping" {
				shoppingCards++
			}
		}
	}
	if len(categories) < 14 || shoppingCards < 6 {
		t.Fatalf("incomplete life catalog: %d categories, %d shopping cards", len(categories), shoppingCards)
	}
	categoryCount := len(categories)
	broad := TrainingInput{RuleIDs: []int{21}, Scene: "life", Count: min(50, categoryCount), Provider: "deepseek"}
	if err := g.prepareScenarioCards(&broad); err != nil {
		t.Fatal(err)
	}
	for _, card := range broad.scenarioCards {
		if !categories[card.Category] {
			t.Fatalf("unexpected or repeated category: %s", card.Category)
		}
		delete(categories, card.Category)
	}
	if len(categories) != categoryCount-broad.Count {
		t.Fatal("broad practice did not draw from a different category for each question")
	}
	narrow := TrainingInput{RuleIDs: []int{19}, Scene: "life", Count: min(50, shoppingCards+1), Provider: "deepseek", ScenarioCategories: []string{"shopping"}}
	if err := g.prepareScenarioCards(&narrow); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for index, card := range narrow.scenarioCards {
		if card.Category != "shopping" || (index < shoppingCards && seen[card.ID]) {
			t.Fatalf("shopping card %d is outside the filter or repeated early: %s", index, card.ID)
		}
		seen[card.ID] = true
	}
	if len(seen) != min(narrow.Count, shoppingCards) {
		t.Fatal("narrow practice did not use enough distinct shopping cards")
	}
}
