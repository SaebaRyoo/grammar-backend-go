package grammar

import (
	"reflect"
	"testing"
)

func TestSceneSelectionNormalizesLegacyAndMixedCustom(t *testing.T) {
	legacy := TrainingInput{Scene: "life", Count: 3, Provider: "bank", CustomScene: "unused description"}
	if err := normalizeSceneSelection(&legacy); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(legacy.Scenes, []string{"life"}) || legacy.CustomScene != "" {
		t.Fatal("legacy fallback or stale custom text failed")
	}
	mixed := TrainingInput{Scene: "life", Scenes: []string{"work", "custom", "work"}, CustomScene: "  a space mission  ", Count: 3, Provider: "deepseek"}
	if err := normalizeSceneSelection(&mixed); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(mixed.Scenes, []string{"work", "custom"}) || mixed.Scene != "work" || mixed.CustomScene != "a space mission" {
		t.Fatal("multi scenario selection was not canonicalized")
	}
}
func TestSceneSelectionRejectsInvalidAndInsufficientSelections(t *testing.T) {
	for _, input := range []TrainingInput{
		{Count: 3, Provider: "deepseek"},
		{Count: 3, Scenes: []string{"unknown"}, Provider: "deepseek"},
		{Count: 3, Scenes: []string{"custom", "work"}, CustomScene: "a mission", Provider: "bank"},
		{Count: 3, Scenes: []string{"custom"}, CustomScene: " ", Provider: "deepseek"},
		{Count: 3, Scenes: []string{"work", "life", "gaming", "history"}, Provider: "deepseek"},
	} {
		if err := normalizeSceneSelection(&input); err == nil {
			t.Fatalf("invalid scenario selection accepted: %+v", input)
		}
	}
}
