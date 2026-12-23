package grammar

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Sources supply their own volumes, content and mix. Grammar generation retains
// its own curriculum and its stricter validation of the four EVU volumes.
type wordSource struct {
	ID    string     `json:"id"`
	Name  string     `json:"name"`
	File  string     `json:"file,omitempty"`
	Books []wordBook `json:"books"`
}
type wordBook struct {
	ID    string     `json:"id"`
	Name  string     `json:"name"`
	Level string     `json:"level"`
	Mix   []string   `json:"mix"`
	Units []wordUnit `json:"units"`
}
type wordUnit struct {
	Unit    int      `json:"unit"`
	Scene   string   `json:"scene"`
	Preview []string `json:"preview"`
	Count   int      `json:"count"`
	Forms   int      `json:"forms"`
	words   []string
}
type wordInput struct {
	RequestID string   `json:"requestId"`
	Source    string   `json:"source"`
	Book      string   `json:"book"`
	Scope     string   `json:"scope"`
	Scenes    []string `json:"scenes,omitempty"`
	Unit      int      `json:"unit,omitempty"`
	Mode      string   `json:"mode"`
	Count     int      `json:"count"`
	Provider  string   `json:"provider"`
}
type wordTarget struct {
	Word       string   `json:"word"`
	Unit       int      `json:"unit"`
	Scene      string   `json:"scene"`
	Level      string   `json:"level"`
	Mode       string   `json:"mode"`
	Neighbours []string `json:"neighbours"`
}
type wordKey struct {
	unit int
	word string
}
type wordProgress struct {
	Source   string `json:"source"`
	Book     string `json:"book"`
	Unit     int    `json:"unit"`
	Word     string `json:"word"`
	Attempts int    `json:"attempts"`
	Correct  int    `json:"correct"`
	Weak     bool   `json:"weak"`
}

var wordModes = []string{"context", "collocation", "confusable", "form"}
var formBase = regexp.MustCompile(`^[a-zA-Z]{3,}$`)

func loadWordSources(root string) ([]wordSource, error) {
	read := func(file string, target any) error {
		b, err := os.ReadFile(filepath.Join(root, "data", file))
		if err != nil {
			return err
		}
		return json.Unmarshal(b, target)
	}
	var sources []wordSource
	if err := read("vocabulary-sources.json", &sources); err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("empty vocabulary source list")
	}
	ids := map[string]bool{}
	for i := range sources {
		src := &sources[i]
		if ids[src.ID] || src.ID == "" || src.Name == "" || len(src.Books) == 0 || !filepath.IsLocal(src.File) {
			return nil, fmt.Errorf("invalid vocabulary source %q", src.ID)
		}
		ids[src.ID] = true
		var units []VocabularyUnit
		if err := read(src.File, &units); err != nil {
			return nil, err
		}
		src.File = ""
		books := map[string]*wordBook{}
		for j := range src.Books {
			b := &src.Books[j]
			if books[b.ID] != nil || b.ID == "" || b.Level == "" || b.Name == "" || len(b.Mix) == 0 {
				return nil, fmt.Errorf("invalid vocabulary volume %q", b.ID)
			}
			for _, m := range b.Mix {
				if !slices.Contains(wordModes, m) {
					return nil, fmt.Errorf("unknown exercise mode %q", m)
				}
			}
			b.Units = nil
			books[b.ID] = b
		}
		for _, u := range units {
			b := books[u.Book]
			if b == nil || u.Unit < 1 || len(u.Words) == 0 || u.Scene != "shared" && sceneLabel(u.Scene) == "" {
				return nil, fmt.Errorf("invalid vocabulary unit %s/%d", u.Book, u.Unit)
			}
			forms := 0
			for _, w := range u.Words {
				if formBase.MatchString(w) {
					forms++
				}
				if strings.TrimSpace(w) == "" || len(w) > 120 {
					return nil, fmt.Errorf("invalid entry in %s/%d", u.Book, u.Unit)
				}
			}
			b.Units = append(b.Units, wordUnit{Unit: u.Unit, Scene: u.Scene, Preview: u.Words[:min(3, len(u.Words))], Count: len(u.Words), Forms: forms, words: u.Words})
		}
		for _, b := range books {
			if len(b.Units) == 0 {
				return nil, fmt.Errorf("empty vocabulary book %q", b.ID)
			}
			slices.SortFunc(b.Units, func(a, b wordUnit) int { return a.Unit - b.Unit })
			for j := 1; j < len(b.Units); j++ {
				if b.Units[j-1].Unit == b.Units[j].Unit {
					return nil, fmt.Errorf("repeated vocabulary unit %s/%d", b.ID, b.Units[j].Unit)
				}
			}
		}
	}
	return sources, nil
}

func (g *Generator) wordBook(input wordInput) (wordBook, error) {
	if !validID(input.RequestID) || input.Count < 1 || input.Count > 30 || input.Mode != "mixed" && !slices.Contains(wordModes, input.Mode) {
		return wordBook{}, generationFailure(400, "请检查题型和练习词数。 / Check the exercise type and word count.")
	}
	for _, src := range g.WordSources {
		if src.ID == input.Source {
			for _, b := range src.Books {
				if b.ID == input.Book {
					return b, nil
				}
			}
		}
	}
	return wordBook{}, generationFailure(400, "请选择有效的词库和册别。 / Choose a valid vocabulary source and volume.")
}

// Round-robin the requested scenes. Keep units distinct for homographs, while
// avoiding repeated surfaces in one round. A review starts with the last miss.
func planWords(b wordBook, in wordInput, progress []wordProgress) ([]wordTarget, error) {
	bad := generationFailure(400, "请选择有效的练习范围。 / Invalid practice scope.")
	groups := []string{""}
	switch in.Scope {
	case "scenes":
		if len(in.Scenes) == 0 || in.Unit != 0 {
			return nil, bad
		}
		groups = in.Scenes
	case "unit":
		if in.Unit < 1 || len(in.Scenes) != 0 {
			return nil, bad
		}
	case "weak":
		if in.Unit != 0 || len(in.Scenes) != 0 {
			return nil, bad
		}
	default:
		return nil, bad
	}
	weak := map[wordKey]bool{}
	for _, p := range progress {
		if p.Weak && p.Source == in.Source && p.Book == in.Book {
			weak[wordKey{p.Unit, p.Word}] = true
		}
	}
	pools := map[string][]wordTarget{}
	for _, u := range b.Units {
		if in.Scope == "unit" && in.Unit != u.Unit {
			continue
		}
		group := ""
		if in.Scope == "scenes" {
			group = u.Scene
			if !slices.Contains(groups, group) {
				continue
			}
		}
		for _, w := range u.words {
			if in.Scope == "weak" && !weak[wordKey{u.Unit, w}] {
				continue
			}
			if in.Mode == "form" && !formBase.MatchString(w) {
				continue
			}
			t := wordTarget{Word: w, Unit: u.Unit, Scene: u.Scene, Level: b.Level, Mode: in.Mode}
			for _, other := range u.words {
				if !strings.EqualFold(w, other) {
					t.Neighbours = append(t.Neighbours, other)
					if len(t.Neighbours) == 4 {
						break
					}
				}
			}
			pools[group] = append(pools[group], t)
		}
	}
	seen := map[string]bool{}
	for _, group := range groups {
		if seen[group] || in.Scope == "scenes" && group == "" {
			return nil, bad
		}
		seen[group] = true
		a := pools[group]
		if len(a) == 0 {
			return nil, generationFailure(400, "这个范围暂时没有适用的词条，请切换题型或范围。 / No eligible words. Change the exercise type or scope.")
		}
		rand.Shuffle(len(a), func(i, j int) { a[i], a[j] = a[j], a[i] })
	}
	var plan []wordTarget
	used := map[string]bool{}
	for len(plan) < in.Count {
		start := len(plan)
		for _, group := range groups {
			for len(pools[group]) > 0 {
				a := pools[group]
				t := a[len(a)-1]
				pools[group] = a[:len(a)-1]
				key := strings.ToLower(t.Word)
				if used[key] {
					continue
				}
				used[key] = true
				if in.Mode == "mixed" {
					t.Mode = b.Mix[len(plan)%len(b.Mix)]
					if t.Mode == "form" && !formBase.MatchString(t.Word) {
						t.Mode = "collocation"
					}
				}
				plan = append(plan, t)
				break
			}
			if len(plan) == in.Count {
				break
			}
		}
		if len(plan) == start {
			break
		}
	}
	return plan, nil
}
