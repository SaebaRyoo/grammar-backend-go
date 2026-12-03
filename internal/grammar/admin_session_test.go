package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"
)

func TestIndependentLearnerAndAdminBrowserSessions(t *testing.T) {
	store, root := integrationStore(t)
	ctx := context.Background()
	cfg := Config{DataRoot: root}
	gen, err := LoadGenerator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(cfg, store, gen)
	web := httptest.NewServer(server.Handler())
	defer web.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	call := func(path string, body map[string]string, want int, result any) []*http.Cookie {
		t.Helper()
		method := http.MethodGet
		var data []byte
		if body != nil {
			method = http.MethodPost
			data, _ = json.Marshal(body)
		}
		req, err := http.NewRequest(method, web.URL+"/api/v1/"+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, res.StatusCode, want)
		}
		if result != nil {
			if err = json.NewDecoder(res.Body).Decode(result); err != nil {
				t.Fatal(err)
			}
		}
		return res.Cookies()
	}
	const password = "only-for-integration-tests"
	makeUser := func(name string) User {
		t.Helper()
		u, _, _, err := server.Auth.authenticate(ctx, learnerSession, "register", NewID()+"@example.test", password, name, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.DB.Exec("DELETE FROM app_users WHERE id=$1", u.ID) })
		return u
	}
	learner, operator := makeUser("Learner"), makeUser("Operator")
	if err = store.SetAdminAccess(ctx, operator.Email, true); err != nil {
		t.Fatal(err)
	}
	var guest struct{ GuestToken string }
	call("auth", nil, 200, &guest)
	if !validOpaqueToken(guest.GuestToken) {
		t.Fatal("missing guest identity")
	}
	q := Exercise{ID: NewID(), RuleID: 2, SectionID: "2-1", Options: []string{"a", "b", "c", "d"}}
	session := Session{ID: NewID(), Owner: "guest:" + tokenHash(guest.GuestToken), RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "work", Provider: "bank", Questions: []Exercise{q}}
	if err = store.SaveSession(ctx, &session); err != nil {
		t.Fatal(err)
	}
	defer store.DB.Exec("DELETE FROM training_sessions WHERE id=$1", session.ID)
	if _, err = store.SubmitAnswer(ctx, session.ID, session.Owner, q.ID, 0); err != nil {
		t.Fatal(err)
	}
	checkProgress := func(wantID string) {
		t.Helper()
		var progress struct {
			User     *User
			Sessions []TrainingSummary
		}
		call("progress", nil, 200, &progress)
		if wantID == "" && progress.User != nil || wantID != "" && (progress.User == nil || progress.User.ID != wantID) {
			t.Fatal("learner identity changed")
		}
		if len(progress.Sessions) != 1 || progress.Sessions[0].ID != session.ID || progress.Sessions[0].AnsweredCount != 1 {
			t.Fatal("practice history changed")
		}
	}
	login := func(user User) map[string]string {
		return map[string]string{"action": "login", "email": user.Email, "password": password}
	}
	logout := map[string]string{"action": "logout"}
	if cookies := call("admin/auth", login(learner), 403, nil); len(cookies) != 0 {
		t.Fatal("rejected login altered browser cookies")
	}
	call("admin/auth", map[string]string{"action": "register", "email": NewID() + "@example.test", "name": "Denied", "password": password}, 400, nil)
	cookies := call("admin/auth", login(operator), 200, nil)
	if len(cookies) != 1 || cookies[0].Name != "grammar_admin_auth" || !cookies[0].HttpOnly || cookies[0].Path != "/api/v1/admin" {
		t.Fatal("unexpected admin login cookie")
	}
	checkProgress("")
	call("auth", login(learner), 200, nil)
	checkProgress(learner.ID)
	var me User
	call("admin/me", nil, 200, &me)
	if me.ID != operator.ID {
		t.Fatal("admin identity changed after learner login")
	}
	call("admin/auth", logout, 200, nil)
	call("admin/me", nil, 401, nil)
	checkProgress(learner.ID)
	call("admin/auth", login(operator), 200, nil)
	checkProgress(learner.ID)
	call("auth", logout, 200, nil)
	call("admin/me", nil, 200, &me)
	if me.ID != operator.ID {
		t.Fatal("learner logout changed admin identity")
	}
}
