package grammar

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"strings"
)

// Freeze the card content so a session can resume after a catalog update.
func (g *Generator) prepareScenarioCards(input *TrainingInput) error {
	if input.Provider == "bank" || len(input.scenarioCards) > 0 || len(g.ScenarioCards) == 0 {
		return nil
	}
	scenes := selectedScenarios(*input)
	if len(scenes) == 1 && scenes[0] == "custom" {
		return nil
	}
	batches, err := planExerciseBatches(*input)
	if err != nil {
		return generationFailure(400, err.Error())
	}
	pools := make(map[string][]*ScenarioCard)
	filtered := make(map[string][]*ScenarioCard)
	for i := range g.ScenarioCards {
		card := &g.ScenarioCards[i]
		pools[card.Scene] = append(pools[card.Scene], card)
		if slices.Contains(input.ScenarioCategories, card.Category) {
			filtered[card.Scene] = append(filtered[card.Scene], card)
		}
	}
	for _, scene := range scenes {
		if scene == "custom" {
			continue
		}
		if len(filtered[scene]) > 0 {
			pools[scene] = filtered[scene]
		}
		if len(pools[scene]) == 0 {
			return generationFailure(400, "No scenario cards are available for the selected topic.")
		}
	}
	lessonTitles := make(map[int]string)
	for _, rule := range g.Content.Rules {
		if !slices.Contains(input.RuleIDs, rule.ID) {
			continue
		}
		lessonTitles[rule.ID] = lessonScenarioTerms(rule, input.SectionIDs)
	}
	plan := make([]*ScenarioCard, 0, input.Count)
	usedCards, usedCategories := map[string]int{}, map[string]int{}
	lastByScene := map[string]*ScenarioCard{}
	for _, batch := range batches {
		for _, ruleID := range batch.ruleOrder {
			scene := scenes[len(plan)%len(scenes)]
			if scene == "custom" {
				plan = append(plan, nil)
				continue
			}
			// Usually favour a matching grammar tag, but leave room for an
			// equally fresh setting even when only one card has the exact tag.
			preferGrammar := rand.IntN(4) != 0
			pool := pools[scene]
			// Reshuffle ties at each draw so a long session doesn't replay the
			// same card sequence when a small category has been used up.
			rand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
			card := slices.MinFunc(pool, func(a, b *ScenarioCard) int {
				// Exhaust each card pool before reusing one, balance categories,
				// and prefer cards that fit the allocated rule and sections.
				if n := cmp.Compare(usedCards[a.ID], usedCards[b.ID]); n != 0 {
					return n
				}
				if a != b && a == lastByScene[scene] {
					return 1
				}
				if a != b && b == lastByScene[scene] {
					return -1
				}
				if n := cmp.Compare(usedCategories[a.Category], usedCategories[b.Category]); n != 0 {
					return n
				}
				if preferGrammar {
					return cmp.Compare(grammarMatch(b, lessonTitles[ruleID]), grammarMatch(a, lessonTitles[ruleID]))
				}
				return 0
			})
			usedCards[card.ID]++
			usedCategories[card.Category]++
			lastByScene[scene] = card
			plan = append(plan, card)
		}
	}
	input.scenarioCards = plan
	return nil
}

// Cards use everyday teaching terms, while some lessons use their formal names.
// Section aliases participate only when that section is included in the exercise.
var scenarioGrammarAliases = map[string][]string{
	"Conditional sentences":                                      {"first conditional", "second conditional", "conditionals"},
	"Embedded questions":                                         {"indirect questions"},
	"Yes/no questions and wh-questions":                          {"question forms"},
	"Commands and exclamations":                                  {"imperatives"},
	"Comparative and superlative adjectives":                     {"comparatives"},
	"Time and condition":                                         {"time clauses", "conditionals"},
	"Reason, purpose and result":                                 {"reason clauses", "purpose clauses"},
	"Conjunctions (and, but, so, because)":                       {"reason clauses"},
	"Future Simple":                                              {"future forms", "polite offers"},
	"Be going to (Future)":                                       {"future forms", "future arrangements"},
	"Present Continuous":                                         {"future arrangements"},
	"Prepositions of time":                                       {"time expressions"},
	"Modal verbs (must, should, have to, may)":                   {"polite requests", "suggestions", "polite offers"},
	"Quantifiers (some, any, much, many, a lot of, few, little)": {"quantity expressions"},
}

func lessonScenarioTerms(rule Rule, sectionIDs []string) string {
	terms := append([]string{rule.Title}, scenarioGrammarAliases[rule.Title]...)
	for _, section := range rule.Sections {
		if len(sectionIDs) == 0 || slices.Contains(sectionIDs, section.ID) {
			terms = append(terms, section.Title)
			terms = append(terms, scenarioGrammarAliases[section.Title]...)
		}
	}
	return strings.ToLower(strings.Join(terms, "\n"))
}

func grammarMatch(card *ScenarioCard, lessonTitles string) int {
	for _, tag := range card.Grammar {
		if strings.Contains(lessonTitles, strings.ToLower(tag)) {
			return 1
		}
	}
	return 0
}
