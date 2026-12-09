package grammar

import (
	"fmt"
	"strings"
	"unicode"
)

// Parts quote the unfilled source verbatim, avoiding offsets that change when
// the blank is filled or when Unicode is counted differently by a client.
type SentencePart struct {
	Text string `json:"text"`
	Role string `json:"role"`
	Kind string `json:"kind,omitempty"`
}

type SentenceStructure struct {
	Sentence []SentencePart   `json:"sentence,omitempty"`
	Options  [][]SentencePart `json:"options,omitempty"`
}

var structureRoles = map[string]bool{
	"subject": true, "predicate": true, "object": true, "complement": true,
	"attributive": true, "adverbial": true, "connector": true, "other": true,
}
var structureKinds = map[string]bool{
	"": true, "noun_phrase": true, "verb_phrase": true, "adjective_phrase": true,
	"adverb_phrase": true, "prepositional_phrase": true, "infinitive_phrase": true,
	"gerund_phrase": true, "participial_phrase": true, "relative_clause": true,
	"adverbial_clause": true, "noun_clause": true, "main_clause": true, "coordinate_clause": true,
}

// Some providers omit role on standalone punctuation or whitespace. Their only
// possible label is neutral; restoring it does not infer a constituent or alter
// source text. Missing labels on words or the exercise blank still fail below.
func normalizeStructureSeparators(structure *SentenceStructure) {
	if structure == nil {
		return
	}
	normalize := func(parts []SentencePart) {
		for index := range parts {
			part := &parts[index]
			if part.Role != "" || part.Kind != "" || part.Text == "" {
				continue
			}
			if strings.IndexFunc(part.Text, func(r rune) bool {
				return r == '_' || (!unicode.IsSpace(r) && !unicode.IsPunct(r))
			}) == -1 {
				part.Role = "other"
			}
		}
	}
	normalize(structure.Sentence)
	for _, parts := range structure.Options {
		normalize(parts)
	}
}

func validateSentenceParts(text string, parts []SentencePart) error {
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
			return fmt.Errorf("structure part %d has an invalid role; use subject, predicate, object, complement, attributive, adverbial, connector or other", index+1)
		}
		if !structureKinds[part.Kind] {
			return fmt.Errorf("structure part %d has an invalid kind; use a permitted phrase/clause kind or omit kind", index+1)
		}
		if strings.Contains(part.Text, "___") && strings.Count(text, "___") != 1 {
			return fmt.Errorf("keep the single ___ blank intact in one structure part")
		}
		annotated = annotated || part.Role != "other" || part.Kind != ""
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
