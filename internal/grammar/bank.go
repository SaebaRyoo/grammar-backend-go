package grammar

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
)

type BankTemplate struct {
	Sentences   []string            `json:"sentences"`
	Structures  []SentenceStructure `json:"structures"`
	Correct     string              `json:"correct"`
	Wrong       []string            `json:"wrong"`
	Explanation string              `json:"explanation"`
}

type questionBank struct {
	Names   []string                       `json:"names"`
	Actions map[string]map[string][]string `json:"actions"`
	Rules   map[int]BankTemplate           `json:"rules"`
}

// Only author-approved combinations are grammatical in a fixed template.
// Resolve the bracketed slots against the textbook index before serving them.
func loadBank(raw []byte, catalog vocabularyCatalog) (*questionBank, error) {
	var bank questionBank
	if err := json.Unmarshal(raw, &bank); err != nil {
		return nil, err
	}
	if len(bank.Rules) == 0 || len(bank.Names) == 0 {
		return nil, fmt.Errorf("incomplete question bank")
	}
	for id, rule := range bank.Rules {
		if len(rule.Sentences) == 0 || len(rule.Wrong) != 3 || rule.Correct == "" || rule.Explanation == "" {
			return nil, fmt.Errorf("incomplete bank template for rule %d", id)
		}
		if len(rule.Structures) != len(rule.Sentences) {
			return nil, fmt.Errorf("missing bank structures for rule %d", id)
		}
		for i, sentence := range rule.Sentences {
			q := Exercise{Sentence: sentence, Options: append([]string{rule.Correct}, rule.Wrong...), Structure: &rule.Structures[i]}
			if err := prepareQuestionStructure(&q); err != nil {
				return nil, fmt.Errorf("bank structure for rule %d, variant %d: %w", id, i+1, err)
			}
			complete := strings.Replace(sentence, "___", rule.Correct, 1)
			if !strings.Contains(sentence, "___") {
				complete = rule.Correct
			}
			if !strings.Contains(complete, "{task}") || !strings.Contains(complete, "{name}") {
				return nil, fmt.Errorf("missing bank slot for rule %d", id)
			}
		}
	}
	for _, scene := range vocabularyScenes {
		for book, units := range catalog[scene.ID] {
			actions, err := resolveBankActions(bank.Actions[book][scene.ID], units)
			if err != nil {
				return nil, fmt.Errorf("bank %s/%s: %w", book, scene.ID, err)
			}
			if len(actions)*len(bank.Names) < 50 {
				return nil, fmt.Errorf("too few bank variants for %s/%s", book, scene.ID)
			}
			bank.Actions[book][scene.ID] = actions
		}
	}
	return &bank, nil
}

// Templates are shared across requests. Copy every level before filling slots
// or shuffling the four option annotations.
func (s SentenceStructure) fillBankSlots(fill func(string) string) *SentenceStructure {
	var expand func([]SentencePart) []SentencePart
	expand = func(template []SentencePart) []SentencePart {
		parts := slices.Clone(template)
		for i := range parts {
			parts[i].Text = fill(parts[i].Text)
			parts[i].Children = expand(parts[i].Children)
		}
		return parts
	}
	result := &SentenceStructure{Sentence: expand(s.Sentence)}
	for _, option := range s.Options {
		result.Options = append(result.Options, expand(option))
	}
	return result
}

func resolveBankActions(patterns []string, units []VocabularyUnit) ([]string, error) {
	words := map[string]string{}
	for _, unit := range units {
		for _, word := range unit.Words {
			words[strings.ToLower(word)] = word
		}
	}
	var actions []string
	for _, pattern := range patterns {
		before, rest, open := strings.Cut(pattern, "[")
		choices, after, closed := strings.Cut(rest, "]")
		if !open || !closed || strings.ContainsAny(after, "[]") {
			return nil, fmt.Errorf("invalid bank pattern %q", pattern)
		}
		for _, choice := range strings.Split(choices, "|") {
			word, ok := words[strings.ToLower(choice)]
			if !ok {
				return nil, fmt.Errorf("word %q missing from the vocabulary", choice)
			}
			if choice == strings.ToLower(choice) {
				word = strings.ToLower(word)
			}
			action := before + word + after
			if slices.Contains(actions, action) {
				return nil, fmt.Errorf("duplicate action %q", action)
			}
			actions = append(actions, action)
		}
	}
	return actions, nil
}

func (g *Generator) generateBank(input TrainingInput) ([]Exercise, error) {
	if g.Content == nil || g.Bank == nil {
		return nil, generationFailure(503, "The question bank is not available.")
	}
	batches, err := planExerciseBatches(input)
	if err != nil {
		return nil, generationFailure(400, err.Error())
	}
	scenes := selectedScenarios(input)
	type poolKey struct{ book, scene string }
	type actionPool struct {
		actions []string
		used    int
	}
	pools := map[poolKey]*actionPool{}
	books := map[int]string{}
	sections := map[int][]string{}
	for _, rule := range g.Content.Rules {
		books[rule.ID] = vocabularyBook(rule.Level)
		for _, section := range selectedSections(input, rule) {
			sections[rule.ID] = append(sections[rule.ID], section.SectionID)
		}
	}
	names := slices.Clone(g.Bank.Names)
	rand.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	rounds := map[int]int{}
	questions := make([]Exercise, 0, input.Count)
	for _, batch := range batches {
		for _, id := range batch.ruleOrder {
			position := len(questions) % len(scenes)
			scene := vocabularySceneID(scenes[position])
			template, ok := g.Bank.Rules[id]
			if !ok || len(sections[id]) == 0 {
				return nil, generationFailure(400, "Select at least one supported lesson section per rule.")
			}
			key := poolKey{books[id], scene}
			pool := pools[key]
			if pool == nil {
				// Shuffle a copy only when this book and scene occur in the plan.
				actions := slices.Clone(g.Bank.Actions[key.book][key.scene])
				if len(actions) == 0 {
					return nil, generationFailure(400, "Choose a built-in scenario for the question bank.")
				}
				rand.Shuffle(len(actions), func(i, j int) { actions[i], actions[j] = actions[j], actions[i] })
				pool = &actionPool{actions: actions}
				pools[key] = pool
			}
			n := pool.used
			pool.used++
			index, pass := n%len(pool.actions), n/len(pool.actions)
			task := pool.actions[index]
			// A repeated action gets a different name on its next pass.
			name := names[(position+index*len(scenes)+pass)%len(names)]
			variant := rounds[id] % len(template.Sentences)
			sentence := template.Sentences[variant]
			fill := strings.NewReplacer("{task}", task, "{name}", name).Replace
			options := []string{fill(template.Correct)}
			for _, wrong := range template.Wrong {
				options = append(options, fill(wrong))
			}
			section := sections[id][rounds[id]%len(sections[id])]
			rounds[id]++
			q := Exercise{
				ID: NewID(), RuleID: id, SectionID: section, Sentence: fill(sentence),
				Options: options, Answer: 0, Explanation: template.Explanation,
				Structure: template.Structures[variant].fillBankSlots(fill),
			}
			q.shuffleOptions()
			questions = append(questions, q)
		}
	}
	return questions, nil
}
