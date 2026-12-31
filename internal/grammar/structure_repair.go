package grammar

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// Use the same literal segments as drafting. A nested clause never has to
// count words or repeat the parent text. Older span responses still undergo
// the strict boundary checks below.
const repairGuide = `For a sentence, return segments for that exact unfilled source. For options, return segments as four arrays of parts, one per option in order. Never change the text, fill ___ or give word numbers.
` + segmentGuide + `
Example for "We ___ early, but it rained.": [["subject","We"],["predicate","___"],["adverbial","early,"],["other","coordinate_clause",[["connector","but"],["subject","it"],["predicate","rained."]]]].`

// Keep all punctuation and whitespace in the original source. The model
// picks word boundaries and constituents, but never rewrites the text.
func wordBoundaries(source string) []int {
	var offsets []int
	inWord := false
	for pos, r := range source {
		if unicode.IsSpace(r) {
			inWord = false
		} else if !inWord {
			// Include leading whitespace in the first constituent.
			if len(offsets) == 0 {
				pos = 0
			}
			offsets = append(offsets, pos)
			inWord = true
		}
	}
	return append(offsets, len(source))
}

type repairSpan struct {
	End      int          `json:"end"`
	Role     string       `json:"role"`
	Kind     string       `json:"kind"`
	Text     string       `json:"text"`
	Children []repairSpan `json:"children"`
}

func restoreParts(source string, spans []repairSpan) ([]SentencePart, error) {
	offsets := wordBoundaries(source)
	var build func([]repairSpan, int, int, int) ([]SentencePart, error)
	build = func(spans []repairSpan, start, stop, depth int) ([]SentencePart, error) {
		if depth > maxClauseDepth || len(spans) == 0 || len(spans) > 32 {
			return nil, fmt.Errorf("invalid part count or nesting depth")
		}
		// Some models restart numbering inside a clause. Translate only when
		// global numbering is impossible and the last end covers the full clause.
		base := 0
		if depth > 0 && spans[0].End <= start && spans[len(spans)-1].End == stop-start {
			base = start
		}
		parts := make([]SentencePart, 0, len(spans))
		for _, span := range spans {
			if span.End <= start-base || span.End > stop-base {
				return nil, fmt.Errorf("use increasing word numbers within the parent")
			}
			span.End += base
			p := SentencePart{Text: source[offsets[start]:offsets[span.End]], Role: span.Role, Kind: span.Kind}
			if span.Text != "" && strings.TrimSpace(span.Text) != strings.TrimSpace(p.Text) {
				return nil, fmt.Errorf("annotation text differs from its word span")
			}
			if len(span.Children) > 0 {
				children, err := build(span.Children, start, span.End, depth+1)
				if err != nil {
					return nil, err
				}
				p.Children = children
			}
			parts = append(parts, p)
			start = span.End
		}
		if start != stop {
			return nil, fmt.Errorf("annotation must cover every word in the source span")
		}
		return parts, nil
	}
	return build(spans, 0, len(offsets)-1, 0)
}

func restoreStructure(q Exercise, raw json.RawMessage) (*SentenceStructure, error) {
	var wire struct {
		Sentence []repairSpan   `json:"sentence"`
		Options  [][]repairSpan `json:"options"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	if strings.Contains(q.Sentence, "___") && len(wire.Options) == 0 {
		parts, err := restoreParts(q.Sentence, wire.Sentence)
		if err != nil {
			return nil, err
		}
		return &SentenceStructure{Sentence: parts}, nil
	}
	if strings.Contains(q.Sentence, "___") || len(wire.Sentence) > 0 || len(wire.Options) != len(q.Options) {
		return nil, fmt.Errorf("provide a separate annotation for each original source")
	}
	var structure SentenceStructure
	for i, option := range q.Options {
		parts, err := restoreParts(option, wire.Options[i])
		if err != nil {
			return nil, err
		}
		structure.Options = append(structure.Options, parts)
	}
	return &structure, nil
}
