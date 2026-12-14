package grammar

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The clients receive only these labels. Index entries and unit numbers stay server-side.
//
//go:embed scenes.json
var sceneData []byte

type vocabularyScene struct {
	ID    string `json:"id"`
	Zh    string `json:"zh"`
	Label string `json:"label"`
	Icon  string `json:"icon"`
}

var vocabularyScenes = func() []vocabularyScene {
	var scenes []vocabularyScene
	if err := json.Unmarshal(sceneData, &scenes); err != nil {
		panic(err)
	}
	return scenes
}()

// Older clients and saved sessions may still send retired IDs.
func vocabularySceneID(id string) string {
	switch id {
	case "life":
		return "home"
	case "gaming":
		return "leisure"
	case "history":
		return "society"
	default:
		return id
	}
}

func sceneLabel(id string) string {
	for _, scene := range vocabularyScenes {
		if scene.ID == vocabularySceneID(id) {
			return scene.Label
		}
	}
	return ""
}

// VocabularyUnit is also used to freeze a small selection from one source unit.
type VocabularyUnit struct {
	Book  string   `json:"book"`
	Unit  int      `json:"unit"`
	Scene string   `json:"scene"`
	Words []string `json:"words"`
}

type vocabularyCatalog map[string]map[string][]VocabularyUnit

// The volume determines the approximate level, not a per-word CEFR rating.
func vocabularyBook(level string) string {
	switch level {
	case "C1":
		return "advanced"
	case "B2":
		return "upper"
	case "B1":
		return "intermediate"
	default:
		return "elementary"
	}
}

func loadVocabulary(root string) (vocabularyCatalog, error) {
	raw, err := os.ReadFile(filepath.Join(root, "data", "vocabulary.json"))
	if err != nil {
		return nil, err
	}
	var units []VocabularyUnit
	if err := json.Unmarshal(raw, &units); err != nil {
		return nil, fmt.Errorf("vocabulary.json: %w", err)
	}
	catalog := vocabularyCatalog{}
	books := map[string]int{"elementary": 60, "intermediate": 100, "upper": 101, "advanced": 101}
	seen := map[string]bool{}
	for _, u := range units {
		key := fmt.Sprintf("%s/%d", u.Book, u.Unit)
		if seen[key] || u.Unit < 1 || u.Unit > books[u.Book] || len(u.Words) == 0 ||
			(u.Scene != "shared" && (sceneLabel(u.Scene) == "" || vocabularySceneID(u.Scene) != u.Scene)) {
			return nil, fmt.Errorf("vocabulary.json: invalid or repeated unit %s (%s)", key, u.Scene)
		}
		seen[key] = true
		words := map[string]bool{}
		for _, word := range u.Words {
			w := strings.ToLower(word)
			if strings.TrimSpace(word) == "" || len(word) > 65 || len(strings.Fields(word)) > 5 || words[w] {
				return nil, fmt.Errorf("vocabulary.json: invalid or duplicate entry in %s", key)
			}
			words[w] = true
		}
		if catalog[u.Scene] == nil {
			catalog[u.Scene] = map[string][]VocabularyUnit{}
		}
		catalog[u.Scene][u.Book] = append(catalog[u.Scene][u.Book], u)
	}
	for book, count := range books {
		for n := 1; n <= count; n++ {
			if !seen[fmt.Sprintf("%s/%d", book, n)] {
				return nil, fmt.Errorf("vocabulary.json: missing %s unit %d", book, n)
			}
		}
		for _, scene := range vocabularyScenes {
			if len(catalog[scene.ID][book]) == 0 {
				return nil, fmt.Errorf("vocabulary.json: no %s words for %s", book, scene.ID)
			}
		}
	}
	return catalog, nil
}
