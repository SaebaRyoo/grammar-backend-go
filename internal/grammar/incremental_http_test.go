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
	"slices"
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
	var failedPlan [5]plannedScenario
	var failures [5]atomic.Int32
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
	selected := []string{"work", "custom", "shopping"}
	const customScene = "Marine conservation research"
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		d := readDraft(t, r)
		var qs []wireQuestion
		failed := false
		for _, a := range d.ScenarioPlan {
			scenario := a.plannedScenario
			index := scenario.QuestionIndex
			want := selected[index%len(selected)]
			if scenario.Scene != want || (want == "custom" && strings.Count(d.Scenario, customScene) != 1) {
				t.Errorf("wrong scenario at offset %d: %+v", index, scenario)
			}
			if scenario.RuleID != 2 || len(scenario.Vocabulary) != 3 {
				t.Errorf("lost vocabulary at %d", index)
			}
			if index == 5 {
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
			if index >= 10 && index < 15 {
				if failures[index-10].Add(1) == 1 {
					failedPlan[index-10] = scenario
					failed = true
					continue
				}
				if !reflect.DeepEqual(failedPlan[index-10], scenario) {
					t.Error("retry replaced the saved vocabulary")
				}
			}
			first, rest, _ := strings.Cut(examples[index], " ")
			q := generationFixtureQuestions(0, 1)[0]
			q.Sentence = "___ " + rest + " (" + scenario.Vocabulary[0] + ")"
			q.Options[0] = first
			q.QuestionIndex = answerIndex(index)
			qs = append(qs, q)
		}
		if failed {
			w.WriteHeader(503)
			return
		}
		writeAI(t, w, qs)
	}))
	defer model.Close()
	config := Config{DeepSeekKey: "test-only", DeepSeekBase: model.URL, DataRoot: root}
	generator, err := LoadGenerator(config)
	if err != nil {
		t.Fatal(err)
	}
	generator.Content = generationFixtureContent()
	generator.Client = model.Client()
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
	created := request("/api/v1/training", TrainingInput{RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "history", Scenes: selected, CustomScene: customScene, Provider: "deepseek", Count: 20})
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
	if len(session.Questions) != 5 || session.QuestionCount != 20 || calls.Load() != 2 {
		t.Fatalf("initial response did not stop at5: %d/%d calls%d", len(session.Questions), session.QuestionCount, calls.Load())
	}
	checkPublic := func(data []byte, count int) {
		t.Helper()
		var public struct {
			GenerationPlan json.RawMessage `json:"generationPlan"`
			Questions      []struct {
				Answer   json.RawMessage `json:"answer"`
				Sentence string          `json:"sentence"`
				Glosses  questionGlosses `json:"glosses"`
			} `json:"questions"`
		}
		if err := json.Unmarshal(data, &public); err != nil || len(public.Questions) != count {
			t.Fatalf("bad public session: %v", err)
		}
		if public.GenerationPlan != nil {
			t.Fatal("private plan exposed")
		}
		for _, q := range public.Questions {
			if q.Answer != nil {
				t.Fatal("answer exposed")
			}
			// The mock model places its assigned term in parentheses.
			hits := q.Glosses.Sentence
			if len(hits) == 0 || !strings.HasSuffix(q.Sentence, "("+hits[len(hits)-1].Text+")") {
				t.Fatalf("assigned term missing from sentence glosses: %q", q.Sentence)
			}
		}
	}
	checkPublic(created.data, 5)
	saved, err := store.GetSession(context.Background(), session.ID, owner)
	if err != nil || saved.GenerationPlan == nil || len(saved.GenerationPlan.Vocabulary) != 20 || !reflect.DeepEqual(saved.GenerationPlan.Input.Scenes, selected) {
		t.Fatal("generation plan did not persist scenarios", err)
	}
	base := "/api/v1/training/" + session.ID
	refill := func(cursor int) result { return request(base+"/refill", map[string]int{"generatedCount": cursor}) }
	var displayed [][]string
	grade := func(q Exercise) {
		t.Helper()
		first, _, _ := strings.Cut(examples[len(displayed)], " ")
		choice := slices.Index(q.Options, first)
		displayed = append(displayed, slices.Clone(q.Options))
		result := request(base+"/answer", map[string]any{"questionId": q.ID, "choice": choice})
		if result.status != 200 {
			t.Fatalf("grade %d %s", result.status, result.data)
		}
		var attempt Attempt
		if err := json.Unmarshal(result.data, &attempt); err != nil || !attempt.Correct || attempt.Answer != choice {
			t.Fatalf("wrong answer for displayed options %v: %s", q.Options, result.data)
		}
	}
	if early := refill(5); early.status != 200 || calls.Load() != 2 {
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
	checkPublic(next.data, 10)
	_ = json.Unmarshal(next.data, &session)
	if len(session.Questions) != 10 || calls.Load() != 4 {
		t.Fatal("wrong second batch")
	}
	if duplicate := refill(5); duplicate.status != 200 || calls.Load() != 4 {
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
	checkPublic(finish.data, 20)
	_ = json.Unmarshal(finish.data, &session)
	if !reflect.DeepEqual(session.Scenes, selected) || session.CustomScene != customScene {
		t.Fatal("refill or resume lost selected scenarios")
	}
	history, err := store.ListSessions(context.Background(), owner)
	if err != nil || len(history) != 1 || !reflect.DeepEqual(history[0].Scenes, selected) || history[0].CustomScene != customScene {
		t.Fatal("training history lost selected scenarios", err)
	}
	if session.CompletedAt == nil || len(session.Attempts) != 20 || calls.Load() != 10 {
		t.Fatalf("wrong completion or repeated model work: attempts%d calls%d", len(session.Attempts), calls.Load())
	}
	for i, options := range displayed {
		if !slices.Equal(session.Questions[i].Options, options) {
			t.Fatalf("saved option order changed for question %d", i)
		}
	}
}
