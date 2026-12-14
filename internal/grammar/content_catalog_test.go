package grammar

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestMergedLessonCatalogKeepsLegacyAPIPaths(t *testing.T) {
	server := routerFixture(t)
	raw := `{"rules":[{"id":21,"slug":"conditionals","sections":[{"id":"21-7"}]},{"id":27,"slug":"mixed","mergedInto":21,"sections":[{"id":"27-1"}]}]}`
	if err := os.WriteFile(filepath.Join(server.Config.DataRoot, "data/content.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()
	for _, path := range []string{"/api/v1/content", "/api/v1/rules"} {
		response := routerCall(handler, "GET", path, "", "")
		var catalog Content
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &catalog) != nil || len(catalog.Rules) != 1 || catalog.Rules[0].ID != 21 {
			t.Fatalf("%s: %d %s", path, response.Code, response.Body.String())
		}
	}
	response := routerCall(handler, "GET", "/api/v1/rules/mixed", "", "")
	var rule Rule
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &rule) != nil || rule.ID != 21 {
		t.Fatal("legacy API path did not resolve to the merged lesson", response.Body.String())
	}
	// Generator input still accepts saved plans that use the old IDs.
	var original Content
	if err := json.Unmarshal([]byte(raw), &original); err != nil {
		t.Fatal(err)
	}
	input := TrainingInput{RuleIDs: []int{27}, SectionIDs: []string{"27-1"}, Scene: "life", Provider: "bank", Count: 3}
	if err := normalizeInput(&input, &original); err != nil {
		t.Fatal("legacy training plan rejected", err)
	}
}

func TestMergedLessonOperationsCombineLegacyActivity(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	const target, previous = 1932471121, 1932471127
	_, err := store.DB.ExecContext(ctx, `INSERT INTO grammar_rules(id,slug,title,level,content) VALUES
	    ($1,'merged-catalog-target','Combined','B1','{}'),
	    ($2,'merged-catalog-previous','Previous','B2',jsonb_build_object('mergedInto',$1::integer))`, target, previous)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.ExecContext(ctx, "DELETE FROM grammar_rules WHERE id IN ($1,$2)", target, previous)
	owner := "catalog-merge:" + NewID()
	defer store.DB.ExecContext(ctx, "DELETE FROM analytics_web_events WHERE owner_key=$1", owner)
	for _, id := range []int{target, previous} {
		if _, err = store.DB.ExecContext(ctx, "INSERT INTO analytics_web_events(event_id,event_type,owner_key,page,rule_id) VALUES($1,'page_view',$2,'lesson',$3)", NewID(), owner, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = store.DB.ExecContext(ctx, "INSERT INTO featured_rules(rule_id) VALUES($1)", previous); err != nil {
		t.Fatal(err)
	}
	reports, err := courseReports(ctx, store.DB, reportPeriod{Start: time.Now().Add(-time.Minute), End: time.Now().Add(time.Minute)}, false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, report := range reports {
		if report.ID == previous {
			t.Fatal("merged course remained in the management catalog")
		}
		if report.ID == target {
			found = true
			if report.Views != 2 || !report.Featured {
				t.Fatal("legacy views or recommendation lost", report)
			}
		}
	}
	if !found {
		t.Fatal("combined course missing")
	}
}

func TestMergedLessonAccuracyCombinesCountsWithoutChangingHistory(t *testing.T) {
	content := &Content{Rules: []Rule{{ID: 21}, {ID: 27, MergedInto: 21}, {ID: 2}}}
	stats := []RuleAccuracy{{RuleID: 21, History: Accuracy{Correct: 2, Total: 3}}, {RuleID: 27, History: Accuracy{Correct: 3, Total: 5}, Today: Accuracy{Correct: 1, Total: 2}}, {RuleID: 2, History: Accuracy{Correct: 1, Total: 1}}}
	original := append([]RuleAccuracy(nil), stats...)
	merged := content.mergedAccuracy(stats)
	if len(merged) != 2 || merged[0].RuleID != 21 || merged[0].History != (Accuracy{Correct: 5, Total: 8}) || merged[0].Today.Total != 2 || !reflect.DeepEqual(original, stats) {
		t.Fatal("merged progress changed the original answer counts", merged, stats)
	}
	if _, _, err := publicRules(json.RawMessage(`[{"id":27,"slug":"mixed","mergedInto":999}]`)); err == nil {
		t.Fatal("missing merge destination accepted")
	}
}
