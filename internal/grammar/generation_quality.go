package grammar

import (
	"fmt"
	"regexp"
	"strings"
)

func completedExample(q Exercise) string {
	if q.Answer < 0 || q.Answer >= len(q.Options) {
		return q.Sentence
	}
	if strings.Contains(q.Sentence, "___") {
		return strings.Replace(q.Sentence, "___", q.Options[q.Answer], 1)
	}
	return q.Options[q.Answer]
}

var properNames = regexp.MustCompile(`\b[A-Z][a-z]+\b`)
var namedPerson = regexp.MustCompile(`\bnamed\s+[A-Z][a-z]+\b`)
var numericWords = regexp.MustCompile(`\d+(?:[.:]\d+)*`)
var notEnglish = regexp.MustCompile(`[^a-z\s]`)
var whiteSpace = regexp.MustCompile(`\s+`)
var preservedInitialWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields("i he she it we they you the a an if when why what where how does do did is are was were will have has had by at on in before after never not there this these those that look please") {
		m[w] = true
	}
	return m
}()

func exampleFingerprint(q Exercise) string {
	text := namedPerson.ReplaceAllString(completedExample(q), "named PERSON")
	text = properNames.ReplaceAllStringFunc(text, func(word string) string {
		if preservedInitialWords[strings.ToLower(word)] {
			return word
		}
		return "PERSON"
	})
	text = strings.ToLower(text)
	text = numericWords.ReplaceAllString(text, "NUMBER")
	text = notEnglish.ReplaceAllString(text, " ")
	return strings.TrimSpace(whiteSpace.ReplaceAllString(text, " "))
}
func sequenceSimilarity[T comparable](a, b []T) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	previous := make([]int, len(b)+1)
	for i := range previous {
		previous[i] = i
	}
	for i := 1; i <= len(a); i++ {
		current := make([]int, len(b)+1)
		current[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}
			current[j] = min(current[j-1]+1, previous[j]+1, previous[j-1]+cost)
		}
		previous = current
	}
	return 1 - float64(previous[len(b)])/float64(max(len(a), len(b), 1))
}
func similarExamples(a, b string) bool {
	aw, bw := strings.Fields(a), strings.Fields(b)
	return a == b || sequenceSimilarity([]rune(a), []rune(b)) >= .84 || (min(len(aw), len(bw)) >= 7 && sequenceSimilarity(aw, bw) >= .75)
}
func assertExerciseDiversity(questions []Exercise) error {
	fingerprints := make([]string, len(questions))
	for i, q := range questions {
		fingerprints[i] = exampleFingerprint(q)
	}
	for i, a := range fingerprints {
		for j := 0; j < i; j++ {
			if similarExamples(a, fingerprints[j]) {
				return fmt.Errorf("questions %d and %d reuse the same sentence template; rewrite with a different action, situation and construction, not different names or numbers", j+1, i+1)
			}
		}
	}
	return nil
}
