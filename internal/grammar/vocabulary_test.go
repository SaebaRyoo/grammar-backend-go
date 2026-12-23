package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestVocabularyIndependentSource(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, contents string) {
		if err := os.WriteFile(filepath.Join(data, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("vocabulary-sources.json", `[
  {"id":"list","name":"List","file":"terms.json","books":[{"id":"main","name":"One","level":"A2","mix":["context"]}]},
  {"id":"second","name":"More","file":"phrases.json","books":[{"id":"main","name":"Two","level":"B2","mix":["collocation"]}]}
 ]`)
	write("terms.json", `[{"book":"main","unit":1,"scene":"travel","words":["reservation","book"]}]`)
	write("phrases.json", `[{"book":"main","unit":7,"scene":"shared","words":["book a room","in advance"]}]`)
	sources, err := loadWordSources(root)
	if err != nil {
		t.Fatal(err)
	}
	g := Generator{WordSources: sources}
	in := wordInput{RequestID: NewID(), Source: "second", Book: "main", Scope: "unit", Unit: 7, Count: 5, Mode: "mixed"}
	b, err := g.wordBook(in)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planWords(b, in, nil)
	if err != nil || len(plan) != 2 || plan[0].Mode != "collocation" || plan[0].Level != "B2" || plan[0].Unit != 7 || b.Units[0].Forms != 0 {
		t.Fatalf("incorrect second source: %v %v", plan, err)
	}
	write("phrases.json", `[{"book":"main","unit":7,"scene":"shared","words":["one"]},{"book":"main","unit":7,"scene":"shared","words":["two"]}]`)
	if _, err = loadWordSources(root); err == nil {
		t.Fatal("duplicate unit should be rejected")
	}
}

func TestVocabularyScopeAndModes(t *testing.T) {
	sources, err := loadWordSources("../..")
	if err != nil || len(sources) == 0 || len(sources[0].Books) != 4 {
		t.Fatal(err)
	}
	g := Generator{WordSources: sources}
	in := wordInput{RequestID: NewID(), Book: "elementary", Source: "evu", Count: 30, Mode: "mixed", Scope: "scenes", Scenes: []string{"home", "travel"}}
	book, err := g.wordBook(in)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planWords(book, in, nil)
	if err != nil || len(plan) != 30 {
		t.Fatal(err, len(plan))
	}
	seen := map[string]bool{}
	for i, x := range plan {
		if x.Scene != in.Scenes[i%2] || seen[x.Word] || x.Mode == "form" && !formBase.MatchString(x.Word) {
			t.Fatal("bad word plan", x)
		}
		seen[x.Word] = true
	}
	in.Scenes = []string{"unknown"}
	if _, err := planWords(book, in, nil); err == nil {
		t.Fatal("invalid scope")
	}
	in.Scenes = nil
	in.Unit = 44
	in.Scope = "unit"
	plan, err = planWords(book, in, nil)
	if err != nil || len(plan) != 3 {
		t.Fatal("small unit not capped", err, len(plan))
	}
	in.Unit = 0
	in.Scope = "weak"
	plan, err = planWords(book, in, []wordProgress{
		{Source: "evu", Book: "elementary", Unit: 29, Word: "bank", Weak: true},
		{Source: "evu", Book: "intermediate", Unit: 27, Word: "bank", Weak: true},
		{Source: "other", Book: "elementary", Unit: 44, Word: "bring", Weak: true},
		{Source: "evu", Book: "elementary", Unit: 44, Word: "take", Weak: false},
	})
	if err != nil || len(plan) != 1 || plan[0].Unit != 29 || plan[0].Word != "bank" {
		t.Fatalf("mixed senses %v %v", plan, err)
	}
	if _, err = planWords(book, in, nil); err == nil {
		t.Fatal("invented weak words")
	}
}

func TestVocabularyValidationAndVariants(t *testing.T) {
	q := wordQuestion{Target: wordTarget{Word: "beauty", Mode: "form"}, wordDraft: wordDraft{Sentence: "The flowers here are ___.", Answers: []string{"beautiful"}, Explanation: "An adjective is needed.", Zh: "此处需要形容词。"}}
	if err := q.validate(); err != nil || !q.accepts(" Beautiful ") || q.accepts("beauty") {
		t.Fatal(err)
	}
	q.Answers = []string{"beauty"}
	if q.validate() == nil {
		t.Fatal("unchanged form accepted")
	}
	q.Target = wordTarget{Word: "make a reservation", Mode: "collocation"}
	q.Sentence = "We should ___ a reservation for dinner."
	q.Options = []string{"make", "do", "try", "arrive"}
	q.Answers = []string{"make"}
	if err := q.validate(); err != nil {
		t.Fatal(err)
	}
	q.Target.Mode = "confusable"
	if q.validate() == nil {
		t.Fatal("wrong target accepted")
	}
	q.Target.Word = "make"
	q.Options[2] = "MAKE"
	if q.validate() == nil {
		t.Fatal("duplicate choice accepted")
	}
}

func TestShortVocabularyContextCanReachReview(t *testing.T) {
	q := wordQuestion{Target: wordTarget{Word: "cold", Mode: "context"}, wordDraft: wordDraft{
		Sentence: "Ice is ___.", Answers: []string{"cold"}, Options: []string{"cold", "hot", "warm", "boiling"},
		Explanation: "Low in temperature.", Zh: "温度低。",
	}}
	if err := q.validate(); err != nil {
		t.Fatal("length alone must not determine whether the context is adequate", err)
	}
	q.Zh = "  "
	if q.validate() == nil {
		t.Fatal("missing explanation accepted")
	}
}

func TestVocabularyHTTPPartialDeliveryAndReview(t *testing.T) {
	store, _ := integrationStore(t)
	guest, _ := newOpaqueToken()
	other, _ := newOpaqueToken()
	owner := "guest:" + tokenHash(guest)
	t.Cleanup(func() {
		store.DB.Exec("DELETE FROM ai_jobs WHERE owner_key=$1", owner)
		store.DB.Exec("DELETE FROM vocabulary_practices WHERE owner_key=$1", owner)
	})
	var reviews, drafts atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Messages []struct{ Content string } }
		_ = json.NewDecoder(r.Body).Decode(&payload)
		var data struct {
			Target   wordTarget
			Sentence string
			Options  []string
			Answers  []string
		}
		_ = json.Unmarshal([]byte(payload.Messages[1].Content), &data)
		if payload.Messages[0].Content == wordReviewPrompt {
			if len(data.Answers) != 0 {
				t.Error("answer leaked to reviewer")
			}
			valid := true
			if data.Options[0] == "bank" && reviews.Add(1) <= maxQuestionAttempts {
				valid = false
			}
			writeExpressionModel(w, map[string]any{"valid": valid, "answers": data.Options[:1], "feedback": "ambiguous context"})
			return
		}
		drafts.Add(1)
		word := data.Target.Word
		sentence := "I deposited cash at the local ___."
		if word == "train" {
			sentence = "Our ___ leaves platform nine at noon."
		}
		writeExpressionModel(w, wordDraft{Sentence: sentence, Options: []string{word, "meadow", "glove", "sailor"}, Answers: []string{word}, Explanation: "Think about the setting.", Zh: "请结合语境。"})
	}))
	defer model.Close()
	cfg := Config{DeepSeekKey: "test", DeepSeekBase: model.URL}
	g := &Generator{Config: cfg, Client: model.Client(), WordSources: []wordSource{{ID: "demo", Books: []wordBook{{ID: "volume", Units: []wordUnit{{Unit: 2, Scene: "travel", words: []string{"bank", "train"}}}}}}}}
	s := NewServer(cfg, store, g)
	defer s.StopAIQueue()
	h := s.Handler()
	call := func(path string, input any, code int) []byte {
		t.Helper()
		return billingTestCall(t, h, "vocabulary"+path, input, "", guest, code)
	}
	in := wordInput{RequestID: NewID(), Source: "demo", Book: "volume", Count: 5, Mode: "context", Scope: "unit", Unit: 2, Provider: "deepseek"}
	type item struct {
		ID     string
		Result *struct {
			Correct bool
			Word    string
		}
	}
	var session struct {
		ID        string
		Count     int
		Questions []item
	}
	decode := func(raw []byte) {
		t.Helper()
		session.Questions = nil
		if err := json.Unmarshal(raw, &session); err != nil {
			t.Fatal(err)
		}
	}
	decode(call("", in, 201))
	path := "/" + session.ID
	if session.Count != 2 {
		t.Fatal(session)
	}
	decode(call("", in, 201))
	if "/"+session.ID != path {
		t.Fatal("duplicate creation")
	}
	billingTestCall(t, h, "vocabulary"+path, nil, "", other, 404)
	refill := func(cursor int, status int) []byte {
		t.Helper()
		return call(path+"/refill", map[string]int{"generatedCount": cursor}, status)
	}
	raw := refill(0, 201)
	if bytes.Contains(raw, []byte("\"answers\"")) || bytes.Contains(raw, []byte("explanation")) || bytes.Contains(raw, []byte("neighbours")) {
		t.Fatal("leaked key")
	}
	decode(raw)
	if len(session.Questions) != 1 || drafts.Load() != maxQuestionAttempts+1 {
		t.Fatal("lost partial delivery")
	}
	decode(refill(0, 200))
	answer := func(i int, a string, status int) []byte {
		t.Helper()
		return call(path+"/answer", map[string]string{"questionId": session.Questions[i].ID, "answer": a}, status)
	}
	answer(0, "a made-up answer", 400)
	decode(answer(0, "glove", 200))
	decode(answer(0, "train", 200))
	if session.Questions[0].Result.Correct {
		t.Fatal("overwrote first result")
	}
	decode(refill(1, 201))
	if len(session.Questions) != 2 || drafts.Load() != maxQuestionAttempts+2 {
		t.Fatal("wrong cursor")
	}
	decode(answer(1, "bank", 200))
	var index struct {
		Progress []wordProgress
		Active   string
	}
	if err := json.Unmarshal(call("", nil, 200), &index); err != nil || len(index.Progress) != 2 || index.Active != "" {
		t.Fatal("progress", err, index)
	}
	if !slices.ContainsFunc(index.Progress, func(w wordProgress) bool { return w.Word == "train" && w.Weak && w.Attempts == 1 }) {
		t.Fatal("weak word not stored")
	}
	in.Scope = "weak"
	in.Unit = 0
	in.RequestID = NewID()
	decode(call("", in, 201))
	if session.Count != 1 {
		t.Fatal("incorrect weak pool")
	}
	path = "/" + session.ID
	decode(refill(0, 201))
	decode(answer(0, "train", 200))
	if !session.Questions[0].Result.Correct {
		t.Fatal("review failed")
	}
	if _, err := store.DB.Exec("UPDATE vocabulary_practices SET expires_at=now()-interval '1 day' WHERE owner_key=$1", owner); err != nil {
		t.Fatal(err)
	}
	if n, err := store.cleanupVocabulary(context.Background(), time.Now(), 5, 5, false); err != nil || n < 2 {
		t.Fatal("cleanup", n, err)
	}
	call(path, nil, 410)
	if err := json.Unmarshal(call("", nil, 200), &index); err != nil || len(index.Progress) != 2 || slices.ContainsFunc(index.Progress, func(w wordProgress) bool { return w.Weak }) {
		t.Fatal("progress after expiration", index)
	}
	if strings.Contains(string(call("", nil, 200)), "meadow") {
		t.Fatal("leaked drafts")
	}
}
