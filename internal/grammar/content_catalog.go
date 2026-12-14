package grammar

import (
	"encoding/json"
	"fmt"
)

// Merged lessons remain available to saved generation plans and foreign keys.
// New catalogs and progress use their destination without rewriting answers.
func (c *Content) canonicalRuleID(id int) int {
	if c != nil {
		for _, rule := range c.Rules {
			if rule.ID == id && rule.MergedInto != 0 {
				return rule.MergedInto
			}
		}
	}
	return id
}

func (c *Content) mergedAccuracy(stats []RuleAccuracy) []RuleAccuracy {
	result := make([]RuleAccuracy, 0, len(stats))
	positions := map[int]int{}
	for _, stat := range stats {
		id := c.canonicalRuleID(stat.RuleID)
		position, exists := positions[id]
		if !exists {
			position = len(result)
			positions[id] = position
			result = append(result, RuleAccuracy{RuleID: id})
		}
		result[position].History.Correct += stat.History.Correct
		result[position].History.Total += stat.History.Total
		result[position].Today.Correct += stat.Today.Correct
		result[position].Today.Total += stat.Today.Total
	}
	return result
}

func publicRules(raw json.RawMessage) (json.RawMessage, map[string]string, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, nil, err
	}
	type identity struct {
		ID         int    `json:"id"`
		Slug       string `json:"slug"`
		MergedInto int    `json:"mergedInto"`
	}
	identities := make([]identity, len(items))
	byID := map[int]identity{}
	for i, item := range items {
		if err := json.Unmarshal(item, &identities[i]); err != nil {
			return nil, nil, err
		}
		byID[identities[i].ID] = identities[i]
	}
	visible := []json.RawMessage{}
	aliases := map[string]string{}
	for i, item := range identities {
		if item.MergedInto == 0 {
			visible = append(visible, items[i])
			continue
		}
		target, ok := byID[item.MergedInto]
		if !ok || target.MergedInto != 0 {
			return nil, nil, fmt.Errorf("invalid merged lesson target %d", item.MergedInto)
		}
		aliases[item.Slug] = target.Slug
	}
	encoded, err := json.Marshal(visible)
	return encoded, aliases, err
}
