package grammar

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func structureFixture() *SentenceStructure {
	return &SentenceStructure{Sentence: []SentencePart{
		{Text: "The book ", Role: "subject", Kind: "noun_phrase"},
		{Text: "that you recommended ", Role: "attributive", Kind: "relative_clause"},
		{Text: "___ ", Role: "predicate"},
		{Text: "useful", Role: "complement", Kind: "adjective_phrase"},
		{Text: ".", Role: "other"},
	}}
}

func TestSentenceStructureValidation(t *testing.T) {
	q := Exercise{Sentence: "The book that you recommended ___ useful.", Options: []string{"is", "are", "be", "being"}, Answer: 0, Structure: structureFixture()}
	if err := validateSentenceStructure(q); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		change func(*Exercise)
	}{
		{"missing", func(q *Exercise) { q.Structure = nil }},
		{"filled answer", func(q *Exercise) { q.Structure.Sentence[2].Text = "is " }},
		{"wrong spacing", func(q *Exercise) { q.Structure.Sentence[0].Text = "The book" }},
		{"unknown label", func(q *Exercise) { q.Structure.Sentence[2].Role = "answer_is_is" }},
		{"unknown kind", func(q *Exercise) { q.Structure.Sentence[2].Kind = "correct_answer" }},
		{"split blank", func(q *Exercise) {
			q.Structure.Sentence = append(q.Structure.Sentence[:2], append([]SentencePart{{Text: "_", Role: "predicate"}, {Text: "__ ", Role: "predicate"}}, q.Structure.Sentence[3:]...)...)
		}},
		{"unannotated", func(q *Exercise) { q.Structure.Sentence = []SentencePart{{Text: q.Sentence, Role: "other"}} }},
		{"unexpected options", func(q *Exercise) { q.Structure.Options = [][]SentencePart{{{Text: "is", Role: "predicate"}}} }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			copy := q
			copy.Structure = structureFixture()
			test.change(&copy)
			if err := validateSentenceStructure(copy); err == nil {
				t.Fatal("invalid structure accepted")
			}
		})
	}
}

func TestSentenceSelectionAnnotatesEveryOptionNeutrally(t *testing.T) {
	q := Exercise{Sentence: "Choose the correct sentence.", Options: []string{"They work.", "They works.", "They working.", "They worked now."}, Answer: 0, Structure: &SentenceStructure{}}
	for _, option := range q.Options {
		q.Structure.Options = append(q.Structure.Options, []SentencePart{
			{Text: "They ", Role: "subject"},
			{Text: strings.TrimPrefix(option, "They "), Role: "predicate"},
		})
	}
	if err := validateSentenceStructure(q); err != nil {
		t.Fatal(err)
	}
	q.Structure.Options = q.Structure.Options[:1]
	if err := validateSentenceStructure(q); err == nil {
		t.Fatal("annotating only the correct answer was accepted")
	}
}

func TestGenerationRetriesMisalignedStructure(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		questions := generationFixtureQuestions(0, 3)
		if calls == 1 {
			questions[0].Structure = &SentenceStructure{Sentence: []SentencePart{{Text: "a completed answer", Role: "predicate"}}}
		}
		writeAI(t, w, questions)
	}))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "key", DeepSeekBase: server.URL}, Client: server.Client()}
	questions, err := g.GenerateInitial(context.Background(), generationFixtureInput())
	if err != nil || calls != 2 || len(questions) != 3 {
		t.Fatalf("invalid structure was not retried: questions=%d calls=%d error=%v", len(questions), calls, err)
	}
	for _, question := range questions {
		if err := validateSentenceStructure(question); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGenerationNormalizesUnlabelledPunctuationWithoutRetry(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		questions := generationFixtureQuestions(0, 3)
		// A real provider response omitted role only on the final period. The
		// source and all meaningful labels were otherwise present.
		questions[0].Structure = &SentenceStructure{Sentence: []SentencePart{
			{Text: strings.TrimSuffix(questions[0].Sentence, "."), Role: "other", Kind: "main_clause"},
			{Text: "."},
		}}
		writeAI(t, w, questions)
	}))
	defer server.Close()
	g := Generator{Content: generationFixtureContent(), Config: Config{DeepSeekKey: "key", DeepSeekBase: server.URL}, Client: server.Client()}
	questions, err := g.GenerateInitial(context.Background(), generationFixtureInput())
	if err != nil || calls != 1 || len(questions) != 3 {
		t.Fatalf("neutral punctuation caused a discarded batch: questions=%d calls=%d error=%v", len(questions), calls, err)
	}
	if part := questions[0].Structure.Sentence[1]; part.Text != "." || part.Role != "other" || part.Kind != "" {
		t.Fatalf("punctuation was not stored neutrally: %+v", part)
	}
	if err := validateSentenceStructure(questions[0]); err != nil {
		t.Fatal(err)
	}
}

func TestStructureNormalizationDoesNotInventConstituentLabels(t *testing.T) {
	for _, text := range []string{" ", ", ", ".\"", "—", "\u3000“”"} {
		structure := &SentenceStructure{Options: [][]SentencePart{{{Text: text}}}}
		normalizeStructureSeparators(structure)
		if structure.Options[0][0].Role != "other" || structure.Options[0][0].Text != text {
			t.Fatalf("neutral separator %q was not preserved", text)
		}
	}
	for _, part := range []SentencePart{
		{Text: "___"}, {Text: "_"}, {Text: "The book"}, {Text: ""},
		{Text: ".", Role: "unknown"}, {Text: ".", Kind: "unknown"},
	} {
		structure := &SentenceStructure{Sentence: []SentencePart{part}}
		normalizeStructureSeparators(structure)
		if !reflect.DeepEqual(structure.Sentence[0], part) {
			t.Fatalf("semantic or invalid annotation was guessed: %+v", part)
		}
		if err := validateSentenceParts(part.Text, structure.Sentence); err == nil {
			t.Fatalf("invalid annotation accepted: %+v", part)
		}
	}
}

func TestStructureValidationIdentifiesExactInvalidField(t *testing.T) {
	for _, test := range []struct {
		part SentencePart
		want string
	}{
		{SentencePart{Role: "other"}, "part 2 needs nonempty exact source text"},
		{SentencePart{Text: "."}, "part 2 is missing role"},
		{SentencePart{Text: ".", Role: "other", Kind: "unknown"}, "part 2 has an invalid kind"},
	} {
		err := validateSentenceParts("It.", []SentencePart{{Text: "It", Role: "subject"}, test.part})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("want precise diagnostic %q, got %v", test.want, err)
		}
	}
}

func TestStructureIsAvailableBeforeAnsweringWithOnlySourceTextAndLabels(t *testing.T) {
	q := Exercise{ID: NewID(), Sentence: "The book that you recommended ___ useful.", Options: []string{"is", "are", "be", "being"}, Answer: 0, Explanation: "Private answer explanation", Structure: structureFixture()}
	// Unknown model fields are discarded when decoding the structured payload.
	raw, _ := json.Marshal(q)
	raw = []byte(strings.Replace(string(raw), `"structure":{`, `"structure":{"answer":0,"explanation":"private",`, 1))
	if err := json.Unmarshal(raw, &q); err != nil {
		t.Fatal(err)
	}
	public := PublicSession(&Session{Questions: []Exercise{q}})
	items := public["questions"].([]map[string]any)
	if !reflect.DeepEqual(items[0]["structure"], q.Structure) {
		t.Fatal("pre-answer annotations missing")
	}
	payload, _ := json.Marshal(items[0])
	if strings.Contains(string(payload), `"answer":`) || strings.Contains(string(payload), "explanation") {
		t.Fatal("answer key leaked in structure payload", string(payload))
	}
}

func TestSentenceStructurePersistsInInitialAndAppendedBatches(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	owner := "structure-test:" + NewID()
	defer store.DB.ExecContext(ctx, "DELETE FROM training_sessions WHERE owner_key=$1", owner)
	question := Exercise{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: "The book that you recommended ___ useful.", Options: []string{"is", "are", "be", "being"}, Answer: 0, Explanation: "The book is singular.", Structure: structureFixture()}
	session := &Session{ID: NewID(), Owner: owner, RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "life", Provider: "deepseek", Questions: []Exercise{question}, QuestionCount: 3}
	if err := store.SaveSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	question.ID = NewID()
	legacy := question
	legacy.ID = NewID()
	legacy.Structure = nil
	if err := store.AppendGenerated(ctx, session.ID, owner, 1, []Exercise{question, legacy}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		loaded, err := store.GetSession(ctx, session.ID, owner)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range loaded.Questions[:2] {
			if !reflect.DeepEqual(item.Structure, structureFixture()) {
				t.Fatal("structure did not survive persistence", item)
			}
		}
		if loaded.Questions[2].Structure != nil {
			t.Fatal("legacy structure must stay optional")
		}
		if _, err := store.SubmitAnswer(ctx, session.ID, owner, loaded.Questions[0].ID, 0); err != nil {
			t.Fatal(err)
		}
	}
}
