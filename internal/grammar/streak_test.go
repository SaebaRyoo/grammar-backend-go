package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStudyStreakCalendarDays(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	owner := "streak-test:" + NewID()
	defer store.DB.Exec("DELETE FROM training_sessions WHERE owner_key = $1", owner)
	defer store.DB.Exec("DELETE FROM lesson_check_attempts WHERE owner_key = $1", owner)

	session := &Session{ID: NewID(), Owner: owner, Scene: "work", Provider: "bank", QuestionCount: 3}
	if err := store.SaveSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	for _, stamp := range []string{"2025-03-06T12:00:00-05:00", "2025-03-08T23:55:00-05:00", "2025-03-09T00:05:00-05:00"} {
		_, err := store.DB.Exec(`INSERT INTO training_attempts
			(session_id, question_id, rule_id, choice, correct, answered_at) VALUES ($1,$2,2,0,false,$3)`,
			session.ID, NewID(), stamp)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, stamp := range []string{"2025-03-09T23:55:00-04:00", "2025-03-10T00:05:00-04:00", "2025-03-13T00:05:00-04:00"} {
		_, err := store.DB.Exec(`INSERT INTO lesson_check_attempts (owner_key, attempt_id, section_id, choice, answered_at)
			VALUES ($1,$2,'1001-1',0,$3)`, owner, NewID(), stamp)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		zone, on, latest string
		count            int
		checked          bool
	}{
		{"America/New_York", "2025-03-10", "2025-03-10", 3, true},
		{"UTC", "2025-03-10", "2025-03-10", 2, true},
		{"America/New_York", "2025-03-11", "2025-03-10", 3, false},
		{"America/New_York", "2025-03-12", "2025-03-10", 0, false},
		{"America/New_York", "2025-03-13", "2025-03-13", 1, true},
	} {
		zone, err := studyLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		now, err := time.Parse(time.RFC3339, tc.on+"T12:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
		got, err := store.studyStreak(ctx, owner, zone, now)
		if err != nil || got.LastStudyDate == nil || *got.LastStudyDate != tc.latest ||
			got.CurrentDays != tc.count || got.CheckedInToday != tc.checked {
			t.Fatalf("%s %s: got %+v, err %v", tc.zone, tc.on, got, err)
		}
	}
}

func TestLessonCheckAndAccountStreak(t *testing.T) {
	store, root := integrationStore(t)
	config := Config{DataRoot: root}
	gen, err := LoadGenerator(config)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(config, store, gen)
	api := server.Handler()
	guest, err := newOpaqueToken()
	if err != nil {
		t.Fatal(err)
	}
	owner := "guest:" + tokenHash(guest)
	defer store.DB.Exec("DELETE FROM lesson_check_attempts WHERE owner_key = $1", owner)
	request := func(method, path, bearer string, answer *lessonAnswer, status int) []byte {
		t.Helper()
		body, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("X-Guest-Token", guest)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if answer != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		response := httptest.NewRecorder()
		api.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("%s returned %d: %s", path, response.Code, response.Body.String())
		}
		return response.Body.Bytes()
	}
	const lessonPath = "/api/lesson-checks/answer"
	const streakPath = "/api/v1/study/streak?timeZone=Asia%2FShanghai"
	choice := 0
	answer := lessonAnswer{SectionID: "1001-1", Choice: &choice, AttemptID: NewID(), TimeZone: "Asia/Shanghai"}
	request(http.MethodGet, "/api/study/streak?timeZone=NoSuchZone", "", nil, 400)
	invalid := answer
	invalid.SectionID = "2-1" // A lesson section without a quick check.
	request(http.MethodPost, lessonPath, "", &invalid, 400)
	invalid = answer
	invalid.Choice = nil
	request(http.MethodPost, lessonPath, "", &invalid, 400)
	var empty StudyStreak
	if err := json.Unmarshal(request(http.MethodGet, streakPath, "", nil, 200), &empty); err != nil || empty != (StudyStreak{}) {
		t.Fatal("recorded a check-in before a valid answer", empty, err)
	}
	var response struct{ Streak StudyStreak }
	if err := json.Unmarshal(request(http.MethodPost, lessonPath, "", &answer, 200), &response); err != nil ||
		!response.Streak.CheckedInToday || response.Streak.CurrentDays != 1 || response.Streak.LastStudyDate == nil {
		t.Fatal("first quick check did not start a streak", response, err)
	}
	request(http.MethodPost, lessonPath, "", &answer, 200)
	var count int
	if err := store.DB.QueryRow("SELECT COUNT(*) FROM lesson_check_attempts WHERE owner_key = $1", owner).Scan(&count); err != nil || count != 1 {
		t.Fatal("retry created another attempt", count, err)
	}
	user, bearer, _, err := server.Auth.authenticate(context.Background(), learnerSession, "register", NewID()+"@example.test", "test-password", "Test", guest)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Exec("DELETE FROM app_users WHERE id = $1", user.ID)
	defer store.DB.Exec("DELETE FROM lesson_check_attempts WHERE owner_key = $1", "user:"+user.ID)
	var progress struct{ Streak StudyStreak }
	if err := json.Unmarshal(request(http.MethodGet, "/api/progress?timeZone=Asia%2FShanghai", bearer, nil, 200), &progress); err != nil ||
		progress.Streak.CurrentDays != 1 || progress.Streak.LastStudyDate == nil || *progress.Streak.LastStudyDate != *response.Streak.LastStudyDate {
		t.Fatal("guest check-in missing in account history", progress, err)
	}
	if err := json.Unmarshal(request(http.MethodGet, streakPath, "", nil, 200), &empty); err != nil || empty != (StudyStreak{}) {
		t.Fatal("account history still accessible with previous guest token", empty, err)
	}
}
