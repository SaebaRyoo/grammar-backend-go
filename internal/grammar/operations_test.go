package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOperationsAPIIsSeparateFromManagementPages(t *testing.T) {
	s := routerFixture(t)
	h := s.Handler()
	for _, path := range []string{"/admin", "/admin/", "/admin/courses", "/admin/assets/main.js"} {
		got := routerCall(h, "GET", path, "", "")
		if got.Code != http.StatusNotFound {
			t.Fatalf("%s: %d %s", path, got.Code, got.Body.String())
		}
	}
	for _, route := range []string{"me", "events", "overview", "learners", "courses"} {
		if got := routerCall(h, "GET", "/api/v1/admin/"+route, "", ""); got.Code != 401 {
			t.Fatalf("anonymous %s: %d", route, got.Code)
		}
	}
}

func TestOperationsAttributionReportsAndManagement(t *testing.T) {
	store, root := integrationStore(t)
	ctx := context.Background()
	cfg := Config{DataRoot: root}
	gen, err := LoadGenerator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(cfg, store, gen)
	h := s.Handler()
	call := func(path string, body any, auth, guest string, want int) []byte {
		t.Helper()
		method := "GET"
		var raw []byte
		if body != nil {
			method = "POST"
			raw, _ = json.Marshal(body)
		}
		r := httptest.NewRequest(method, "/api/v1/"+path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		if guest != "" {
			r.Header.Set("X-Guest-Token", guest)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w.Body.Bytes()
	}
	user, token, _, err := s.Auth.authenticate(ctx, learnerSession, "register", "ops-"+NewID()+"@example.test", "ops-password", "运营回归测试", "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Exec("DELETE FROM app_users WHERE id=$1", user.ID)
	accountOwner := "user:" + user.ID
	guest, err := newOpaqueToken()
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Exec("DELETE FROM analytics_web_events WHERE owner_key IN ($1,$2)", accountOwner, "guest:"+tokenHash(guest))
	defer store.DB.Exec("DELETE FROM training_sessions WHERE owner_key=$1", accountOwner)
	defer store.DB.Exec("DELETE FROM lesson_check_attempts WHERE owner_key=$1", accountOwner)

	view := map[string]string{"id": NewID(), "type": "page_view", "page": "lesson", "ruleSlug": "present-simple-2"}
	call("analytics/events", view, "", guest, http.StatusNoContent)
	call("analytics/events", view, "", guest, http.StatusNoContent)
	call("analytics/events", map[string]string{"id": NewID(), "type": "training_complete", "page": "training"}, "", guest, 400)
	call("analytics/events", map[string]string{"id": NewID(), "type": "page_view", "page": "/private?token=x"}, "", guest, 400)
	if _, _, _, err = s.Auth.authenticate(ctx, learnerSession, "login", user.Email, "ops-password", "", guest); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = store.DB.QueryRow("SELECT count(*) FROM analytics_web_events WHERE owner_key=$1 AND event_id=$2 AND rule_id=2", accountOwner, view["id"]).Scan(&count); err != nil || count != 1 {
		t.Fatalf("retry/guest attribution: count %d, error %v", count, err)
	}
	followPath := "admin/learners/" + user.ID + "/followup"
	on := map[string]bool{"followup": true}
	call("admin/overview", nil, token, "", 401)
	call(followPath, on, token, "", 401)
	call("admin/courses/2/featured", map[string]bool{"featured": true}, token, "", 401)
	if err = store.SetAdminAccess(ctx, user.Email, true); err != nil {
		t.Fatal(err)
	}
	_, adminToken, _, err := s.Auth.authenticate(ctx, adminSession, "login", user.Email, "ops-password", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var identity struct{ User User }
	if err = json.Unmarshal(call("auth", nil, token, "", 200), &identity); err != nil || !identity.User.IsAdmin {
		t.Fatal("the learning site cannot discover the operator's dashboard entry", err)
	}
	call("admin/me", nil, token, "", 401)
	call("auth", nil, adminToken, "", 401)
	call("admin/overview?days=10000", nil, adminToken, "", 400)
	call("admin/events?cursor=invalid", nil, adminToken, "", 400)
	call("admin/events?type=unknown", nil, adminToken, "", 400)

	// Commit practice facts through the same store as the public answer API.
	q := Exercise{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: "He ___ here.", Options: []string{"works", "work", "working", "worked"}, Answer: 0}
	session := Session{ID: NewID(), Owner: accountOwner, RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "work", Provider: "bank", Questions: []Exercise{q}}
	if err = store.SaveSession(ctx, &session); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		call("training/"+session.ID+"/answer", map[string]any{"questionId": q.ID, "choice": 0}, token, "", 200)
	}
	lesson := map[string]any{"sectionId": "1001-1", "attemptId": NewID(), "choice": 0}
	for range 2 {
		call("lesson-checks/answer", lesson, token, "", 200)
	}
	want := map[string]int{"page_view": 1, "sign_up": 1, "training_start": 1, "training_answer": 1, "training_complete": 1, "lesson_check": 1}
	rows, err := store.DB.Query("SELECT event_type,count(*) FROM operations_events WHERE owner_key=$1 GROUP BY event_type", accountOwner)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var kind string
		if err = rows.Scan(&kind, &count); err != nil {
			t.Fatal(err)
		}
		if count != want[kind] {
			t.Fatalf("event %s count %d", kind, count)
		}
		delete(want, kind)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if len(want) != 0 {
		t.Fatalf("missing facts: %v", want)
	}
	var summary struct {
		Current reportTotals
		Trend   []trendDay
	}
	if err = json.Unmarshal(call("admin/overview?days=14", nil, adminToken, "", 200), &summary); err != nil || len(summary.Trend) != 14 || summary.Current.Completed < 1 || summary.Current.Completed > summary.Current.Starts {
		t.Fatal("invalid cohort or daily trend", summary, err)
	}

	call(followPath, on, adminToken, "", 200)
	var learners struct{ Items []learnerReport }
	filter := "admin/learners?followup=true&q=" + url.QueryEscape(user.Email)
	if err = json.Unmarshal(call(filter, nil, adminToken, "", 200), &learners); err != nil || len(learners.Items) != 1 || !learners.Items[0].Followup || learners.Items[0].Answers != 2 {
		t.Fatal("followup search or activity counts", learners, err)
	}
	call(followPath, map[string]bool{"followup": false}, adminToken, "", 200)
	if err = json.Unmarshal(call(filter, nil, adminToken, "", 200), &learners); err != nil || len(learners.Items) != 0 {
		t.Fatal("followup removal", err)
	}

	// Create a test-owned course so recommendation checks preserve all other curation.
	const courseID = 1932471002
	_, err = store.DB.Exec("INSERT INTO grammar_rules(id,slug,title,level,content) VALUES($1,$2,'Ops test','A1','{}')", courseID, "ops-"+NewID())
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Exec("DELETE FROM grammar_rules WHERE id=$1", courseID)
	for _, flag := range []bool{true, true, false} {
		call("admin/courses/1932471002/featured", map[string]bool{"featured": flag}, adminToken, "", 200)
		var featured struct{ RuleIDs []int }
		if err = json.Unmarshal(call("featured-rules", nil, "", "", 200), &featured); err != nil || slices.Contains(featured.RuleIDs, courseID) != flag {
			t.Fatal("public recommendations did not reflect saved state", err)
		}
	}
	// Identical timestamps exercise the secondary cursor keys and duplicate retry at the rate limit.
	_, err = store.DB.Exec(`INSERT INTO analytics_web_events(event_id,event_type,owner_key,page)
		SELECT gen_random_uuid(),'page_view',$1,'home' FROM generate_series(1,120)`, accountOwner)
	if err != nil {
		t.Fatal(err)
	}
	call("analytics/events", view, token, "", 204)
	call("analytics/events", map[string]string{"id": NewID(), "type": "page_view", "page": "rules"}, token, "", 429)
	type page struct {
		Items      []eventReport
		NextCursor string
	}
	var first, second page
	path := "admin/events?type=page_view"
	if err = json.Unmarshal(call(path, nil, adminToken, "", 200), &first); err != nil || len(first.Items) != listSize || first.NextCursor == "" {
		t.Fatal("first event page", err)
	}
	if err = json.Unmarshal(call(path+"&cursor="+url.QueryEscape(first.NextCursor), nil, adminToken, "", 200), &second); err != nil || len(second.Items) != listSize {
		t.Fatal("second event page", err)
	}
	seen := map[string]bool{}
	for _, e := range append(first.Items, second.Items...) {
		if seen[e.ID] || !validID(e.ID) || e.Type != "page_view" {
			t.Fatal("unstable / unfiltered event pagination")
		}
		seen[e.ID] = true
	}
	if strings.Contains(string(call(path, nil, adminToken, "", 200)), accountOwner) {
		t.Fatal("raw owner key in event list")
	}
	if err = store.SetAdminAccess(ctx, user.Email, false); err != nil {
		t.Fatal(err)
	}
	call("admin/me", nil, adminToken, "", 403)
}

func TestOperationsCountsDistinctLearnersAndCompletedCohorts(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	start := time.Date(2080, 6, 10, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	owner := "ops-cohort:" + NewID()
	// Only sessions created inside the interval belong to its denominator.
	// A later completion must not retroactively increase the comparison period.
	for _, session := range []struct {
		created   time.Time
		completed any
	}{
		{start.Add(-time.Hour), start.Add(time.Hour)},
		{start, start.Add(time.Hour)},
		{start.Add(time.Hour), end},
		{end.Add(-time.Hour), nil},
	} {
		_, err = tx.ExecContext(ctx, `INSERT INTO training_sessions
			(id,owner_key,rule_ids,section_ids,scene,provider,created_at,completed_at,expires_at,question_count)
			VALUES($1,$2,'{2}','{}','work','bank',$3,$4,$5,3)`, NewID(), owner, session.created, session.completed, end.AddDate(0, 0, 7))
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, at := range []time.Time{start, start.AddDate(0, 0, 1), end} {
		_, err = tx.ExecContext(ctx, `INSERT INTO analytics_web_events(event_id,event_type,owner_key,page,occurred_at)
			VALUES($1,'page_view',$2,'home',$3)`, NewID(), owner+"-visitor", at)
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := periodTotals(ctx, tx, start, end)
	if err != nil || got != (reportTotals{Active: 2, Views: 2, Starts: 3, Completed: 1}) {
		t.Fatalf("unexpected period totals: %+v, %v", got, err)
	}
}
