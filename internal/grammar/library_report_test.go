package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestCoverageUsesCompleteSentencesOnly(t *testing.T) {
	catalog := vocabularyCatalog{
		"work":   {"elementary": {{Unit: 1, Words: []string{"check", "check-in", "train", "flight"}}}},
		"shared": {"advanced": {{Unit: 2, Words: []string{"TRAIN", "home"}}}},
	}
	v := indexTargets(catalog)
	v.count(Exercise{Sentence: "We ___ in, then check again after training.", Options: []string{"check", "train"}, Explanation: "A flight home."}, 3, 2, true)
	v.count(Exercise{Sentence: "Which train goes home?", Options: []string{"The train", "My flight."}, Answer: 1}, 1, 0, false)
	v.words["home"].Assigned = true
	var r libraryReport
	r.summarize(v)
	if r.All != (coverageCount{Total: 5, Used: 3, Answered: 2, Ready: 2, Assigned: 1}) || r.Thematic.Total != 4 || r.Books["advanced"].Used != 0 {
		t.Fatalf("unexpected coverage %+v", r.All)
	}
	if v.words["check-in"].Questions != 3 || v.words["check"].Questions != 3 || v.words["flight"].Answered != 0 {
		t.Fatal("punctuation, repeated matches or distractors counted incorrectly")
	}
}

func TestLibraryReportContainsOnlyCatalogTermsAndAggregates(t *testing.T) {
	store, root := integrationStore(t)
	var b bytes.Buffer
	if err := store.LibraryStats(context.Background(), root, false, &b); err != nil {
		t.Fatal(err)
	}
	var report libraryReport
	if err := json.Unmarshal(b.Bytes(), &report); err != nil || report.All.Total < 8000 || report.Thematic.Total < 6000 || len(report.Words) > 0 {
		t.Fatal("wrong report", err)
	}
	b.Reset()
	if err := store.LibraryStats(context.Background(), root, true, &b); err != nil {
		t.Fatal(err)
	}
	page := b.String()
	if !strings.Contains(page, `"Words":[`) || strings.Contains(page, "ZgotmplZ") || strings.Contains(page, "owner_key") || strings.Contains(page, "session_id") {
		t.Fatal("unexpected report data")
	}
}
