package grammar

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTextbookScope(t *testing.T) {
	n := 0
	for _, ex := range textbookExercises {
		if ex.Topic == "" || ex.Text == "" || len(ex.Examples) == 0 {
			t.Fatal("missing context", ex.Topic)
		}
		n += len(ex.Examples)
	}
	if n != 182 {
		t.Fatalf("unexpected open item count %d", n)
	}
	for _, tc := range []struct {
		exercise, n, answer string
		ok                  bool
	}{
		{"1.1", "2", "He's tying", false},
		{"16.2", "2", "example", false},
		{"16.2", "5", "example", true},
		{"76.4", "8", "a Canadian / Canadians", true},
		{"76.1", "4c", "the yen", true},
		{"113.2", "6a", "he was ill", true},
		{"8.3", "2", "  ", false},
		{"8.3", "2", strings.Repeat("x", 501), false},
		{"extra-21", "12", "example", true},
	} {
		in := textbookInput{Exercise: tc.exercise, Language: "zh", Answers: map[string]string{tc.n: tc.answer}}
		if in.valid() != tc.ok {
			t.Errorf("unexpected eligibility for %s %s", tc.exercise, tc.n)
		}
	}
}

func TestTextbookIncompleteReview(t *testing.T) {
	in := &textbookInput{Answers: map[string]string{"2": "one", "3": "two"}}
	ok := textbookComment{Number: "2", Correct: boolPointer(true), Comment: "Good."}
	fix := textbookComment{Number: "3", Correct: boolPointer(false), Comment: "Change the tense.", Correction: "I have been there."}
	for i, rows := range [][]textbookComment{{ok, fix}, {ok}, {ok, ok}, {ok, {Number: "3", Comment: "No verdict."}}, {ok, {Number: "3", Correct: boolPointer(false), Comment: "Missing correction."}}, {ok, {Number: "4", Correct: boolPointer(true), Comment: "Unknown."}}} {
		if (&textbookFeedback{Reviews: rows}).validFor(in) != (i == 0) {
			t.Errorf("invalid verdict for fixture %d", i)
		}
	}
}

func TestTextbookQueue(t *testing.T) {
	store, _ := integrationStore(t)
	guest, _ := newOpaqueToken()
	other, _ := newOpaqueToken()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != 2 || body.Messages[0].Content != textbookPrompt || !strings.Contains(body.Messages[1].Content, "Write four sentences about yourself") || !strings.Contains(body.Messages[1].Content, "haven't travelled") {
			t.Error("missing book context or submitted answer")
		}
		writeExpressionModel(w, textbookFeedback{Reviews: []textbookComment{{Number: "2", Correct: boolPointer(true), Comment: "时态正确。"}}})
	}))
	defer model.Close()
	cfg := Config{OpenAIKey: "test", OpenAIBase: model.URL}
	s := NewServer(cfg, store, &Generator{Config: cfg})
	defer s.StopAIQueue()
	h := s.Handler()
	aiPost(t, h, "textbook/review", guest, textbookInput{Exercise: "1.1", Language: "en", Answers: map[string]string{"2": "not open"}}, 400)
	id := aiPost(t, h, "textbook/review", guest, textbookInput{Exercise: "8.3", Language: "zh", Answers: map[string]string{"2": "I haven't travelled by bus this week."}}, 202)
	defer store.DB.Exec("DELETE FROM ai_jobs WHERE id=$1", id)
	raw := awaitAI(t, h, guest, id, 200)
	if !strings.Contains(string(raw), "时态正确") {
		t.Fatal(string(raw))
	}
	awaitAI(t, h, other, id, 404)
	var cleared bool
	if err := store.DB.QueryRow("SELECT payload IS NULL AND textbook_result IS NOT NULL FROM ai_jobs WHERE id=$1", id).Scan(&cleared); err != nil || !cleared {
		t.Fatal("unexpected job retention", err)
	}
}
