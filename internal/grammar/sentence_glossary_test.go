package grammar

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode"
)

func TestGlossaryCoversGrammarCatalog(t *testing.T) {
	g, err := LoadGenerator(Config{DataRoot: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	for _, books := range g.Vocabulary {
		for _, units := range books {
			for _, u := range units {
				for _, w := range u.Words {
					hits := g.glossary.match(w)
					if len(hits) != 1 || hits[0].Text != w || hits[0].Word != strings.ToLower(w) || strings.IndexFunc(hits[0].Meaning, func(r rune) bool { return unicode.Is(unicode.Han, r) }) < 0 {
						t.Fatalf("missing or misaligned definition of %q: %+v", w, hits)
					}
				}
			}
		}
	}
}

func TestGlossaryUsesWholeVisibleWordsAndLongestPhrases(t *testing.T) {
	g, err := LoadGenerator(Config{DataRoot: "../.."})
	if err != nil {
		t.Fatal(err)
	}
	d := g.glossary
	hits := d.match("🧳 CHECKED  IN online, check‑in. Train’s train!")
	if len(hits) != 4 || hits[0].Start != 3 || hits[0].Text != "CHECKED  IN online" || hits[0].Word != "check in online" || hits[1].Word != "check-in" || hits[2].Text != "Train" || hits[3].Text != "train" {
		t.Fatal(hits)
	}
	for _, text := range []string{"retrainzzz", "___", "未收录"} {
		if got := d.match(text); len(got) != 0 {
			t.Fatalf("unexpected match for %q: %+v", text, got)
		}
	}
	for _, text := range []string{"check ___ in", "check. In"} {
		if got := d.match(text); len(got) != 1 || got[0].Word != "check" {
			t.Fatalf("crossed blank or punctuation: %+v", got)
		}
	}
	if got := d.match("I’m sorry I’m late."); len(got) != 1 || got[0].Word != "i'm sorry i'm late" {
		t.Fatal(got)
	}
	if got := d.match("training"); len(got) != 1 || got[0].Word != "training" {
		t.Fatal("exact word lost to inflection", got)
	}
	for source, want := range map[string]string{
		"A return ticket.":   "return ticket",
		"the media coverage": "media coverage",
		"a return.":          "a return",
		"a bit of":           "a bit of",
	} {
		got := d.match(source)
		if len(got) != 1 || got[0].Word != want || got[0].Text != want || got[0].Start != strings.Index(source, want) {
			t.Errorf("%q: want whole phrase %q, got %+v", source, want, got)
		}
	}
	q := Exercise{Sentence: "Choose the correct sentence.", Options: []string{"Check in.", "Check-in!", "Xyzzy.", "I took the train."}, Explanation: "secret", Answer: 1}
	a := d.publicSession(&Session{Questions: []Exercise{q}})
	q.Answer = 3
	b := d.publicSession(&Session{Questions: []Exercise{q}})
	if !reflect.DeepEqual(a, b) {
		t.Fatal("glosses depend on the answer key")
	}
	h := a["questions"].([]map[string]any)[0]["glosses"].(*questionGlosses)
	if len(h.Sentence) != 0 || len(h.Options) != 4 || h.Options[0][0].Word != "check in" || h.Options[1][0].Word != "check-in" || h.Options[2] != nil || h.Options[3][0].Word != "take the train" {
		t.Fatal(h)
	}
}

func TestCompletedGlossesOnlyAfterGrading(t *testing.T) {
	store, root := integrationStore(t)
	g, err := LoadGenerator(Config{DataRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	q := Exercise{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: "She ___ the train.", Options: []string{"took", "takes", "taken", "taking"}, Explanation: "secret"}
	s := &Session{ID: NewID(), Owner: "glosses:" + NewID(), RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Questions: []Exercise{q}, Scene: "travel", Provider: "bank"}
	if err := store.SaveSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer store.DB.ExecContext(ctx, "DELETE FROM training_sessions WHERE id=$1", s.ID)
	before, _ := json.Marshal(g.glossary.publicSession(s))
	if strings.Contains(string(before), "secret") || strings.Contains(string(before), "take the train") || !strings.Contains(string(before), `"word":"train"`) {
		t.Fatal(string(before))
	}
	for _, choice := range []int{1, 0} {
		a, err := store.SubmitAnswer(ctx, s.ID, s.Owner, q.ID, choice)
		if err != nil {
			t.Fatal(err)
		}
		got := g.glossary.graded(a)
		if got.Correct || len(got.Glosses) != 1 || got.Glosses[0].Text != "took the train" || got.Glosses[0].Meaning != "乘火车" {
			t.Fatal(got)
		}
	}
	loaded, err := store.GetSession(ctx, s.ID, s.Owner)
	if err != nil {
		t.Fatal(err)
	}
	a := g.glossary.publicSession(loaded)["attempts"].([]Attempt)[0]
	if len(a.Glosses) != 1 || a.Glosses[0].Word != "take the train" {
		t.Fatal(a)
	}
}
