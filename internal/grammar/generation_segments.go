package grammar

import (
	"encoding/json"
	"strings"
)

// Selection exercises have four independent sources. A partial set cannot
// be displayed or shuffled with the options.
func questionSegments(q Exercise, raw json.RawMessage) *SentenceStructure {
	if strings.Contains(q.Sentence, "___") {
		return structureFromSegments(q.Sentence, raw)
	}
	var options []json.RawMessage
	if json.Unmarshal(raw, &options) != nil || len(options) != len(q.Options) {
		return nil
	}
	var structure SentenceStructure
	for i, source := range q.Options {
		parts := structureFromSegments(source, options[i])
		if parts == nil {
			return nil
		}
		structure.Options = append(structure.Options, parts.Sentence)
	}
	return &structure
}

// A leaf quotes its source once, with an optional phrase kind. A clause has the form
// [role,kind,children]. Rebuild parent text only from verified leaves, so the
// model cannot independently change a clause and its constituent words.
func structureFromSegments(source string, raw json.RawMessage) *SentenceStructure {
	var leaves []SentencePart
	var parse func(json.RawMessage, int) []SentencePart
	parse = func(raw json.RawMessage, depth int) []SentencePart {
		var rows [][]json.RawMessage
		if depth > maxClauseDepth || json.Unmarshal(raw, &rows) != nil || len(rows) == 0 || len(rows) > 32 {
			return nil
		}
		parts := make([]SentencePart, len(rows))
		for i, row := range rows {
			p := &parts[i]
			if len(row) < 2 || json.Unmarshal(row[0], &p.Role) != nil {
				return nil
			}
			if len(row) > 3 {
				return nil
			}
			if len(row) == 3 {
				if json.Unmarshal(row[1], &p.Kind) != nil || p.Kind == "" {
					return nil
				}
				if len(row[2]) > 0 && row[2][0] == '[' {
					p.Children = parse(row[2], depth+1)
					if len(p.Children) == 0 {
						return nil
					}
					continue
				}
			}
			if json.Unmarshal(row[len(row)-1], &p.Text) != nil || p.Text == "" {
				return nil
			}
			leaves = append(leaves, *p)
		}
		return parts
	}
	parts := parse(raw, 0)
	if len(parts) == 0 {
		return nil
	}
	aligned := alignSentenceParts(source, leaves, 0)
	if len(aligned) != len(leaves) {
		return nil
	}
	var assemble func([]SentencePart) string
	assemble = func(group []SentencePart) string {
		var text strings.Builder
		for i := range group {
			p := &group[i]
			if len(p.Children) > 0 {
				p.Text = assemble(p.Children)
			} else {
				p.Text = aligned[0].Text
				aligned = aligned[1:]
			}
			text.WriteString(p.Text)
		}
		return text.String()
	}
	if assemble(parts) != source {
		return nil
	}
	return &SentenceStructure{Sentence: parts}
}
