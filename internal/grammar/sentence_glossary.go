package grammar

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"
)

type glossaryEntry struct {
	Word    string   `json:"word"`
	Meaning string   `json:"meaning"`
	Forms   []string `json:"forms,omitempty"`
}

// Index only the words available to grammar generation. Forms are lookup
// aliases, never new words to sample or hints to send to the model.
type sentenceGlossary map[string]*glossaryEntry

func loadSentenceGlossary(root string, catalog vocabularyCatalog) (sentenceGlossary, error) {
	raw, err := os.ReadFile(filepath.Join(root, "data", "vocabulary-glossary.json"))
	if err != nil {
		return nil, err
	}
	var entries []glossaryEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("vocabulary-glossary.json: %w", err)
	}
	words := make(map[string]bool)
	for _, volumes := range catalog {
		for _, units := range volumes {
			for _, unit := range units {
				for _, word := range unit.Words {
					words[strings.ToLower(word)] = true
				}
			}
		}
	}
	index := make(sentenceGlossary, len(entries)*2)
	for i := range entries {
		e := &entries[i]
		if !words[e.Word] || strings.TrimSpace(e.Meaning) == "" {
			continue
		}
		index[e.Word] = e
		for _, form := range e.Forms {
			if !words[form] {
				index[form] = e
			}
		}
	}
	return index, nil
}

type wordGloss struct {
	Start   int    `json:"start"` // UTF-16 offset in the displayed string, as in JS slice()
	Text    string `json:"text"`
	Word    string `json:"word"`
	Meaning string `json:"meaning"`
}

type questionGlosses struct {
	Sentence []wordGloss   `json:"sentence,omitempty"`
	Options  [][]wordGloss `json:"options,omitempty"`
}

var glossaryToken = regexp.MustCompile(`[\pL\pN]+(?:['’‐‑-][\pL\pN]+)*`)
var glossaryPunctuation = strings.NewReplacer("’", "'", "‐", "-", "‑", "-")

// Match from the first token only. Never join across punctuation or a blank,
// and keep check-in distinct from the verb check in.
func (d sentenceGlossary) longest(text string, tokens [][]int) (entry *glossaryEntry, count, end int) {
	var key string
	for j, token := range tokens[:min(5, len(tokens))] {
		if j > 0 {
			if strings.TrimSpace(text[tokens[j-1][1]:token[0]]) != "" {
				break
			}
			key += " "
		}
		key += strings.ToLower(glossaryPunctuation.Replace(text[token[0]:token[1]]))
		if e := d[key]; e != nil {
			entry, count, end = e, j+1, token[1]
		} else if base, ok := strings.CutSuffix(key, "'s"); ok && d[base] != nil {
			entry, count, end = d[base], j+1, strings.LastIndexAny(text[:token[1]], "'’")
		}
	}
	return
}

func (d sentenceGlossary) match(text string) []wordGloss {
	if len(d) == 0 {
		return nil
	}
	tokens := glossaryToken.FindAllStringIndex(text, -1)
	var matches []wordGloss
	bytePos, offset := 0, 0
	for i := 0; i < len(tokens); i++ {
		entry, count, end := d.longest(text, tokens[i:])
		if entry == nil {
			continue
		}
		// In "a return ticket", prefer "return ticket" to "a return".
		// Keep the article when it belongs to the full expression ("a bit of").
		if count > 1 && i+count < len(tokens) {
			first, _, _ := strings.Cut(entry.Word, " ")
			if first == "a" || first == "an" || first == "the" {
				if _, n, _ := d.longest(text, tokens[i+1:]); n >= count {
					continue
				}
			}
		}
		start := tokens[i][0]
		for _, r := range text[bytePos:start] {
			offset += utf16.RuneLen(r)
		}
		bytePos = start
		matches = append(matches, wordGloss{offset, text[start:end], entry.Word, entry.Meaning})
		i += count - 1
	}
	return matches
}

// Only accept visible strings here. In particular, don't inspect which
// option is correct or try inserting an option into an ungraded blank.
func (d sentenceGlossary) question(sentence string, options []string) *questionGlosses {
	var result questionGlosses
	if strings.Contains(sentence, "___") {
		result.Sentence = d.match(sentence)
	}
	for i, option := range options {
		if hits := d.match(option); len(hits) > 0 {
			if result.Options == nil {
				result.Options = make([][]wordGloss, len(options))
			}
			result.Options[i] = hits
		}
	}
	if result.Sentence == nil && result.Options == nil {
		return nil
	}
	return &result
}

func (d sentenceGlossary) graded(a Attempt) Attempt {
	if a.completed != "" {
		a.Glosses = d.match(a.completed)
	}
	return a
}
