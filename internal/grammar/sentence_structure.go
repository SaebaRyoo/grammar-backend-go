package grammar

import (
	"fmt"
	"strings"
	"unicode"
)

// Parts quote the unfilled source verbatim, avoiding offsets that change when
// the blank is filled or when Unicode is counted differently by a client.
type SentencePart struct {
	Text     string         `json:"text"`
	Role     string         `json:"role"`
	Kind     string         `json:"kind,omitempty"`
	Children []SentencePart `json:"children,omitempty"`
}

type SentenceStructure struct {
	Sentence []SentencePart   `json:"sentence,omitempty"`
	Options  [][]SentencePart `json:"options,omitempty"`
}

var structureRoles = map[string]bool{
	"subject": true, "predicate": true, "object": true, "complement": true,
	"attributive": true, "adverbial": true, "connector": true, "other": true,
	"predicative": true, "object_complement": true, "direct_object": true,
	"indirect_object": true, "auxiliary": true, "appositive": true, "determiner": true,
	"dummy_subject": true, "subject_predicate": true,
}
var structureKinds = map[string]bool{
	"": true, "noun_phrase": true, "verb_phrase": true, "adjective_phrase": true,
	"adverb_phrase": true, "prepositional_phrase": true, "infinitive_phrase": true,
	"gerund_phrase": true, "participial_phrase": true, "relative_clause": true,
	"adverbial_clause": true, "noun_clause": true, "main_clause": true, "coordinate_clause": true,
}

const maxClauseDepth = 3

// Only unambiguous aliases are safe. Unknown labels on words need a new
// analysis, never a guess based on the position of the gap or the answer key.
func normalizePart(part *SentencePart) {
	code := func(s string) string {
		return strings.ReplaceAll(strings.Join(strings.Fields(strings.ToLower(s)), "_"), "-", "_")
	}
	part.Role, part.Kind = code(part.Role), code(part.Kind)
	switch part.Role {
	case "verb", "predicate_verb":
		part.Role = "predicate"
	case "subject_complement":
		part.Role = "predicative"
	case "conjunction", "conjunctive":
		part.Role = "connector"
	case "auxiliary_verb":
		part.Role = "auxiliary"
	case "", "punctuation", "space", "separator":
		if part.Kind == "" && part.Text != "" && strings.IndexFunc(part.Text, func(r rune) bool {
			return r == '_' || (!unicode.IsSpace(r) && !unicode.IsPunct(r))
		}) == -1 {
			part.Role = "other"
		}
	}
}

func normalizeStructureSeparators(structure *SentenceStructure) {
	if structure == nil {
		return
	}
	var normalize func([]SentencePart, int)
	normalize = func(parts []SentencePart, depth int) {
		for index := range parts {
			part := &parts[index]
			normalizePart(part)
			if depth < maxClauseDepth {
				normalize(part.Children, depth+1)
			}
		}
	}
	normalize(structure.Sentence, 0)
	for _, parts := range structure.Options {
		normalize(parts, 0)
	}
}

func validateSentenceParts(text string, parts []SentencePart) error {
	return validatePartsAtDepth(text, parts, 0)
}

func validatePartsAtDepth(text string, parts []SentencePart, depth int) error {
	if depth > maxClauseDepth {
		return fmt.Errorf("nest clauses at most %d levels deep", maxClauseDepth)
	}
	if len(parts) == 0 || len(parts) > 32 {
		return fmt.Errorf("provide 1–32 structure parts for each sentence")
	}
	var source strings.Builder
	annotated := false
	for index, part := range parts {
		if part.Text == "" {
			return fmt.Errorf("structure part %d needs nonempty exact source text", index+1)
		}
		if part.Role == "" {
			return fmt.Errorf("structure part %d is missing role; include a permitted role on every part, including other for punctuation and spaces", index+1)
		}
		if !structureRoles[part.Role] {
			return fmt.Errorf("structure part %d has an invalid role; use a permitted constituent role", index+1)
		}
		if !structureKinds[part.Kind] {
			return fmt.Errorf("structure part %d has an invalid kind; use a permitted phrase/clause kind or omit kind", index+1)
		}
		if strings.Contains(part.Text, "___") && strings.Count(text, "___") != 1 {
			return fmt.Errorf("keep the single ___ blank intact in one structure part")
		}
		if len(part.Children) > 0 {
			if !strings.HasSuffix(part.Kind, "_clause") {
				return fmt.Errorf("structure part %d: only clauses may have children", index+1)
			}
			if err := validatePartsAtDepth(part.Text, part.Children, depth+1); err != nil {
				return fmt.Errorf("structure part %d children: %w", index+1, err)
			}
		}
		annotated = annotated || (part.Role != "other" || part.Kind != "") && strings.TrimSpace(part.Text) != ""
		source.WriteString(part.Text)
	}
	if source.String() != text {
		return fmt.Errorf("structure parts must reconstruct the original text exactly, including spaces and punctuation")
	}
	if !annotated {
		return fmt.Errorf("structure parts must identify at least one constituent")
	}
	if strings.Contains(text, "___") {
		intact := false
		for _, part := range parts {
			intact = intact || strings.Contains(part.Text, "___")
		}
		if !intact {
			return fmt.Errorf("keep ___ intact in one structure part")
		}
	}
	return nil
}

func validateSentenceStructure(q Exercise) error {
	if q.Structure == nil {
		return fmt.Errorf("include structure annotations for every question")
	}
	if strings.Contains(q.Sentence, "___") {
		if len(q.Structure.Options) != 0 {
			return fmt.Errorf("annotate the unfilled sentence only for blank questions")
		}
		return validateSentenceParts(q.Sentence, q.Structure.Sentence)
	}
	if len(q.Structure.Sentence) != 0 || len(q.Structure.Options) != len(q.Options) {
		return fmt.Errorf("sentence-selection questions need one structure for every option")
	}
	for index, parts := range q.Structure.Options {
		if err := validateSentenceParts(q.Options[index], parts); err != nil {
			return fmt.Errorf("option %d: %w", index+1, err)
		}
	}
	return nil
}

// Model output often omits spaces between adjacent parts or the last period.
// Reattach boundary punctuation from the *unfilled* source, in order. Never
// search ahead past a word, an apostrophe, a hyphen or a single underscore.
func alignSentenceParts(source string, parts []SentencePart, depth int) []SentencePart {
	if len(parts) == 0 || len(parts) > 32 || depth > maxClauseDepth {
		return parts
	}
	boundary := func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(".,!?;:()“”\"", r)
	}
	var quoted strings.Builder
	for _, p := range parts {
		quoted.WriteString(p.Text)
	}
	exact := quoted.String() == source
	result := make([]SentencePart, 0, len(parts))
	rest := source
	for _, part := range parts {
		if part.Text == "" && len(part.Children) == 0 {
			continue
		}
		if !exact {
			words := strings.TrimFunc(part.Text, boundary)
			if words == "" {
				if len(part.Children) != 0 {
					return parts
				}
				continue
			}
			next := strings.TrimLeftFunc(rest, boundary)
			if !strings.HasPrefix(next, words) {
				return parts
			}
			end := len(rest) - len(next) + len(words)
			// Keep a closing comma or period with the preceding constituent.
			end = len(rest) - len(strings.TrimLeft(rest[end:], ".,!?;:”)"))
			part.Text, rest = rest[:end], rest[end:]
		}
		result = append(result, part)
	}
	if !exact {
		if len(result) == 0 || strings.TrimFunc(rest, boundary) != "" {
			return parts
		}
		result[len(result)-1].Text += rest
	}
	for i := range result {
		p := &result[i]
		p.Children = alignSentenceParts(p.Text, p.Children, depth+1)
	}
	return result
}

// Enforce the annotation format for new questions. Whether these labels
// describe the actual grammar is a separate question for the reviewer.
func checkClauseLayout(parts []SentencePart) error {
	for i, p := range parts {
		if strings.HasSuffix(p.Kind, "_clause") {
			if len(p.Children) == 0 {
				return fmt.Errorf("split clause %d into its internal constituents using children", i+1)
			}
			if p.Role == "other" && p.Kind != "main_clause" && p.Kind != "coordinate_clause" {
				return fmt.Errorf("identify the role of clause %d in its parent", i+1)
			}
			if err := checkClauseLayout(p.Children); err != nil {
				return fmt.Errorf("clause %d: %w", i+1, err)
			}
		} else if p.Role == "other" && strings.Contains(p.Text, "___") {
			return fmt.Errorf("label the role of the unfilled gap")
		}
	}
	return nil
}

// The fixed offline bank has no independent reviewer. Keep its stricter
// template checks separate from the range of sentences a model can write.
func checkBankConstituents(parts []SentencePart) error {
	main := false
	var subjects, predicates, roles int
	for i, p := range parts {
		if len(p.Children) != 0 {
			if err := checkBankConstituents(p.Children); err != nil {
				return fmt.Errorf("clause %d: %w", i+1, err)
			}
			main = main || p.Kind == "main_clause"
		}
		if p.Role != "other" && strings.TrimSpace(p.Text) != "" {
			roles++
			switch p.Role {
			case "subject":
				subjects++
			case "predicate", "subject_predicate":
				predicates++
			}
		}
	}
	if subjects > 1 && predicates > 1 || main && predicates > 0 {
		return fmt.Errorf("separate each subject and predicate pair into its own clause with children")
	}
	if !main && (predicates == 0 || roles < 2) {
		return fmt.Errorf("identify the predicate and the other constituents of the clause separately")
	}
	return nil
}

func prepareQuestionStructure(q *Exercise) error {
	s := q.Structure
	if s != nil {
		normalizeStructureSeparators(s)
		if strings.Contains(q.Sentence, "___") {
			s.Sentence = alignSentenceParts(q.Sentence, s.Sentence, 0)
			s.Options = nil
		} else if len(s.Options) == len(q.Options) {
			s.Sentence = nil
			for i, option := range q.Options {
				s.Options[i] = alignSentenceParts(option, s.Options[i], 0)
			}
		}
	}
	if err := validateSentenceStructure(*q); err != nil {
		return err
	}
	return checkStructureParts(s, checkClauseLayout)
}

func prepareBankStructure(q *Exercise) error {
	if err := prepareQuestionStructure(q); err != nil {
		return err
	}
	return checkStructureParts(q.Structure, checkBankConstituents)
}

func checkStructureParts(s *SentenceStructure, check func([]SentencePart) error) error {
	if len(s.Sentence) > 0 {
		return check(s.Sentence)
	}
	for i, parts := range s.Options {
		if err := check(parts); err != nil {
			return fmt.Errorf("option %d: %w", i+1, err)
		}
	}
	return nil
}
