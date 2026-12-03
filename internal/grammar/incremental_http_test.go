package grammar

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestIncrementalHTTPStartsFastAndRefillsWithoutBlockingGrading(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("requires isolated TEST_DATABASE_URL")
	}
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(10)
	orm, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{DB: db, ORM: orm, RetentionDays: 7}
	root, _ := filepath.Abs("../..")
	if err = store.Migrate(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	token := strings.ReplaceAll(NewID(), "-", "") + strings.ReplaceAll(NewID(), "-", "")
	owner := "guest:" + tokenHash(token)
	defer db.Exec("DELETE FROM training_sessions WHERE owner_key=$1", owner)
	var calls atomic.Int32
	failedPlan := make(chan []plannedScenario, 1)
	started := make(chan struct{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	examples := incrementalExamples()
	selected := []string{"work", "custom", "life"}
	const customScene = "Marine conservation research"
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		var prompt struct {
			Allocation []RuleAllocation  `json:"questionAllocation"`
			Previous   []string          `json:"previousExamplesToAvoid"`
			Scenarios  []plannedScenario `json:"scenarioPlan"`
		}
		if err := json.Unmarshal([]byte(body.Messages[1].Content), &prompt); err != nil {
			t.Error(err)
			return
		}
		// Validate the persisted scene rotation on every batch, including retries.
		if len(prompt.Scenarios) == 0 {
			t.Error("selected scenarios missing from model request")
		}
		for index, scenario := range prompt.Scenarios {
			want := selected[(len(prompt.Previous)+index)%len(selected)]
			if scenario.Scene != want || (want == "custom" && scenario.Description != customScene) {
				t.Errorf("wrong scenario at offset %d: %+v", len(prompt.Previous)+index, scenario)
			}
			if scenario.RuleID != 2 ||
				(want == "custom" && scenario.Card != nil) ||
				(want == "work" && (scenario.Card == nil || scenario.Card.Category != "work")) ||
				(want == "life" && (scenario.Card == nil || scenario.Card.Category != "shopping")) {
				t.Errorf("lost allocated scenario card at offset %d", len(prompt.Previous)+index)
			}
		}
		if call == 2 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		if call == 3 {
			failedPlan <- prompt.Scenarios
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":{"code":"temporarily_unavailable"}}`))
			return
		}
		if call == 4 && !reflect.DeepEqual(<-failedPlan, prompt.Scenarios) {
			t.Error("retry replaced the saved question scenarios")
		}
		index := len(prompt.Previous)
		questions := []wireQuestion{}
		for _, item := range prompt.Allocation {
			for n := 0; n < item.Count; n++ {
				first, rest, _ := strings.Cut(examples[index], " ")
				questions = append(questions, wireQuestion{RuleID: item.RuleID, SectionID: "2-1", Sentence: "___ " + rest, Options: []string{first, "incorrect one", "incorrect two", "incorrect three"}, Answer: answerIndex(0), Explanation: "The main clause supplies the required grammatical relation. 主句体现了要求的语法关系。"})
				index++
			}
		}
		writeAI(t, w, questions)
	}))
	defer model.Close()
	content := generationFixtureContent()
	config := Config{DeepSeekKey: "test-only", DeepSeekBase: model.URL, DataRoot: root}
	cards, err := loadScenarioCards(root)
	if err != nil {
		t.Fatal(err)
	}
	generator := &Generator{Config: config, Content: content, ScenarioCards: cards, Client: model.Client()}
	api := httptest.NewServer(NewServer(config, store, generator).Handler())
	defer api.Close()
	type result struct {
		status int
		data   []byte
	}
	request := func(path string, body any) result {
		var reader io.Reader
		method := "GET"
		if body != nil {
			data, _ := json.Marshal(body)
			reader = bytes.NewReader(data)
			method = "POST"
		}
		req, _ := http.NewRequest(method, api.URL+path, reader)
		req.Header.Set("X-Guest-Token", token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		response, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Error(e)
			return result{}
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		return result{response.StatusCode, data}
	}
	created := request("/api/v1/training", TrainingInput{RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "history", Scenes: selected, ScenarioCategories: []string{"work", "shopping"}, CustomScene: customScene, Provider: "deepseek", Count: 20})
	if created.status != 201 {
		t.Fatalf("create %d %s", created.status, created.data)
	}
	var session Session
	if err = json.Unmarshal(created.data, &session); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(session.Scenes, selected) || session.Scene != selected[0] || session.CustomScene != customScene {
		t.Fatal("create did not preserve selected scenarios")
	}
	if len(session.Questions) != 5 || session.QuestionCount != 20 || calls.Load() != 1 {
		t.Fatalf("initial response did not stop at5: %d/%d calls%d", len(session.Questions), session.QuestionCount, calls.Load())
	}
	var public map[string]any
	_ = json.Unmarshal(created.data, &public)
	if _, ok := public["generationPlan"]; ok {
		t.Fatal("private plan exposed")
	}
	for _, q := range public["questions"].([]any) {
		if _, ok := q.(map[string]any)["answer"]; ok {
			t.Fatal("answer exposed")
		}
	}
	saved, err := store.GetSession(context.Background(), session.ID, owner)
	if err != nil || saved.GenerationPlan == nil || len(saved.GenerationPlan.ScenarioCards) != 20 || !reflect.DeepEqual(saved.GenerationPlan.Input.Scenes, selected) {
		t.Fatal("generation plan did not persist scenarios", err)
	}
	base := "/api/v1/training/" + session.ID
	refill := func(cursor int) result { return request(base+"/refill", map[string]int{"generatedCount": cursor}) }
	grade := func(q Exercise) {
		result := request(base+"/answer", map[string]any{"questionId": q.ID, "choice": 0})
		if result.status != 200 {
			t.Fatalf("grade %d %s", result.status, result.data)
		}
	}
	if early := refill(5); early.status != 200 || calls.Load() != 1 {
		t.Fatal("generated unnecessary early batch")
	}
	for i := 0; i < 3; i++ {
		grade(session.Questions[i])
	}
	completed := make(chan result, 1)
	go func() { completed <- refill(5) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("prefetch did not start")
	}
	grade(session.Questions[3]) // This must complete while the model is deliberately blocked.
	if duplicate := refill(5); duplicate.status != 202 {
		t.Fatalf("concurrent refill: %d %s", duplicate.status, duplicate.data)
	}
	close(release)
	next := <-completed
	if next.status != 201 {
		t.Fatalf("refill %d %s", next.status, next.data)
	}
	_ = json.Unmarshal(next.data, &session)
	if len(session.Questions) != 10 || calls.Load() != 2 {
		t.Fatal("wrong second batch")
	}
	if duplicate := refill(5); duplicate.status != 200 || calls.Load() != 2 {
		t.Fatal("old cursor generated another batch")
	}
	for i := 4; i < 8; i++ {
		grade(session.Questions[i])
	}
	failed := refill(10)
	if failed.status != 502 {
		t.Fatalf("expected retryable model failure: %d %s", failed.status, failed.data)
	}
	snapshot := request(base, nil)
	_ = json.Unmarshal(snapshot.data, &session)
	if len(session.Attempts) != 8 || len(session.Questions) != 10 || session.GenerationStatus != "failed" {
		t.Fatal("failure lost saved progress")
	}
	if session.Billing == nil || !session.Billing.NeedsConfirmation || session.Billing.Held != 0 || session.Billing.Settled != 20 {
		t.Fatal("failed batch did not release unused trial credits", session.Billing)
	}
	if unconfirmed := refill(10); unconfirmed.status != 409 {
		t.Fatal("released trial resumed without confirmation", unconfirmed.status)
	}
	quoted := request("/api/v1/billing/quotes", map[string]string{"sessionId": session.ID})
	if quoted.status != 201 {
		t.Fatalf("resume quote %d %s", quoted.status, quoted.data)
	}
	var resumeQuote BillingQuote
	if err = json.Unmarshal(quoted.data, &resumeQuote); err != nil {
		t.Fatal(err)
	}
	retry := request(base+"/refill", map[string]any{"generatedCount": 10, "quoteId": resumeQuote.ID})
	if retry.status != 201 {
		t.Fatalf("retry %d %s", retry.status, retry.data)
	}
	_ = json.Unmarshal(retry.data, &session)
	for i := 8; i < 13; i++ {
		grade(session.Questions[i])
	}
	last := refill(15)
	if last.status != 201 {
		t.Fatalf("last refill %d %s", last.status, last.data)
	}
	_ = json.Unmarshal(last.data, &session)
	if len(session.Questions) != 20 || session.CompletedAt != nil || session.GenerationStatus != "complete" {
		t.Fatal("generated count confused with answered completion")
	}
	for i := 13; i < 20; i++ {
		grade(session.Questions[i])
	}
	finish := request(base, nil)
	_ = json.Unmarshal(finish.data, &session)
	if !reflect.DeepEqual(session.Scenes, selected) || session.CustomScene != customScene {
		t.Fatal("refill or resume lost selected scenarios")
	}
	history, err := store.ListSessions(context.Background(), owner)
	if err != nil || len(history) != 1 || !reflect.DeepEqual(history[0].Scenes, selected) || history[0].CustomScene != customScene {
		t.Fatal("training history lost selected scenarios", err)
	}
	if session.CompletedAt == nil || len(session.Attempts) != 20 || calls.Load() != 5 {
		t.Fatalf("wrong completion or repeated model work: attempts%d calls%d", len(session.Attempts), calls.Load())
	}
}
