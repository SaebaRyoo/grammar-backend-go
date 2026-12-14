package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestExpressionMissingMigrationHasSpecificPublicError(t *testing.T) {
	missingTable := &pgconn.PgError{Code: "42P01", Message: "private schema details"}
	for _, err := range []error{missingTable, fmt.Errorf("query failed: %w", missingTable)} {
		response := httptest.NewRecorder()
		writeExpressionError(response, err)
		var body struct{ Error, Code string }
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if response.Code != 503 || body.Code != "EXPRESSION_NOT_READY" || !strings.Contains(body.Error, "初始化") {
			t.Fatal("missing migration was not identified", response.Code, body)
		}
		if strings.Contains(response.Body.String(), missingTable.Message) {
			t.Fatal("database details leaked to client")
		}
	}
	response := httptest.NewRecorder()
	writeExpressionError(response, &APIError{Status: 429, Code: "EXPRESSION_LIMIT", Message: "Limit reached."})
	if response.Code != 429 || !strings.Contains(response.Body.String(), "EXPRESSION_LIMIT") {
		t.Fatal("unrelated error was changed")
	}
}

func expressionTaskFixture() ExpressionTask {
	return ExpressionTask{Title: "A change of plans", Setting: "Your hike has been cancelled because of rain. Message a friend to arrange an alternative.", Role: "A friend organizing a day out", Audience: "Your hiking partner", Goals: []string{"Explain the change", "Suggest another activity"}, Vocabulary: []ExpressionWord{{"forecast", "weather prediction"}, {"postpone", "move to a later time"}, {"available", "free to meet"}, {"instead", "as an alternative"}, {"indoor activity", "something to do inside"}}}
}

func expressionFeedbackFixture(answer string) ExpressionFeedback {
	return ExpressionFeedback{Summary: "Your message is understandable.", TaskResponse: "The explanation is clear; you can add a suggested activity.", Grammar: []ExpressionGrammar{}, Corrections: []ExpressionCorrection{}, ImprovedAnswer: answer, ReferenceAnswer: "Rain is forecast for Saturday. Could we go to a museum instead?", NextStep: "How could you invite your friend to suggest a time?"}
}

func TestExpressionValidation(t *testing.T) {
	input := ExpressionInput{RequestID: NewID(), Topic: "travel", Level: "B1", Provider: "deepseek", Language: "zh"}
	if err := validateExpressionInput(&input); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*ExpressionInput){
		func(i *ExpressionInput) { i.Provider = "bank" },
		func(i *ExpressionInput) { i.Topic = "unknown" },
		func(i *ExpressionInput) { i.Level = "C2" },
		func(i *ExpressionInput) { i.Language = "unknown" },
		func(i *ExpressionInput) { i.RequestID = "bad" },
		func(i *ExpressionInput) { i.Topic, i.CustomTopic = "custom", "  " },
	} {
		bad := input
		mutate(&bad)
		if err := validateExpressionInput(&bad); errorStatus(err) != 400 {
			t.Fatal("invalid request accepted", bad, err)
		}
	}
	if !validateExpressionTask(ptrTask(expressionTaskFixture())) {
		t.Fatal("valid task rejected")
	}
	for _, mutate := range []func(*ExpressionTask){
		func(q *ExpressionTask) { q.Vocabulary[0].Word = "We will postpone our hike." },
		func(q *ExpressionTask) { q.Vocabulary[1] = q.Vocabulary[0] },
		func(q *ExpressionTask) { q.Goals = []string{"Use ___"} },
	} {
		bad := expressionTaskFixture()
		mutate(&bad)
		if validateExpressionTask(&bad) {
			t.Fatal("invalid task accepted", bad)
		}
	}
	answer := "I can meet on Sunday."
	feedback := expressionFeedbackFixture(answer)
	if !validateExpressionFeedback(&feedback, answer) {
		t.Fatal("valid alternative without corrections rejected")
	}
	feedback.Corrections = []ExpressionCorrection{{Original: "I goes", Revised: "I go", Explanation: "Subject agreement", Kind: "error"}}
	if validateExpressionFeedback(&feedback, answer) {
		t.Fatal("invented correction accepted")
	}
	feedback = expressionFeedbackFixture(answer)
	feedback.Grammar = []ExpressionGrammar{{Name: "Past simple", Evidence: "I went", Explanation: "A completed action"}}
	if validateExpressionFeedback(&feedback, answer) {
		t.Fatal("invented grammatical evidence accepted")
	}
	for _, text := range []string{"", "  ", "123!!!", strings.Repeat("a", 1501)} {
		if _, err := normalizeExpressionAnswer(text); errorStatus(err) != 400 {
			t.Fatal("invalid writing accepted", err)
		}
	}
}

func ptrTask(task ExpressionTask) *ExpressionTask { return &task }

func writeExpressionModel(w http.ResponseWriter, value any) {
	raw, _ := json.Marshal(value)
	WriteJSON(w, 200, map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": string(raw)}, "finish_reason": "stop"}}})
}

func TestExpressionModelSeparatesBriefFromFeedback(t *testing.T) {
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body.Messages) != 2 {
			t.Error("expected system and data messages")
			return
		}
		if body.Messages[0].Content == expressionTaskPrompt {
			if !strings.Contains(body.Messages[1].Content, "vocabularySeed") || !strings.Contains(body.Messages[1].Content, "postpone") || strings.Contains(body.Messages[1].Content, "grammar") || strings.Contains(body.Messages[1].Content, "ruleId") {
				t.Error("generation received a target grammar")
			}
			writeExpressionModel(w, expressionTaskFixture())
		} else if body.Messages[0].Content == expressionFeedbackPrompt {
			if !strings.Contains(body.Messages[1].Content, `"learnerText":"I can meet on Sunday."`) {
				t.Error("feedback omitted learner text")
			}
			writeExpressionModel(w, expressionFeedbackFixture("I can meet on Sunday."))
		} else {
			t.Error("unexpected prompt")
		}
	}))
	defer model.Close()
	g := &Generator{Config: Config{DeepSeekKey: "test-key", DeepSeekBase: model.URL}, Vocabulary: vocabularyCatalog{"travel": {"intermediate": {{Scene: "travel", Unit: 46, Book: "intermediate", Words: []string{"postpone", "available", "forecast"}}}}}}
	input := ExpressionInput{Topic: "travel", Level: "B1", Provider: "deepseek", Language: "en"}
	task, err := g.expressionTask(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = g.expressionFeedback(context.Background(), &ExpressionPractice{Input: input, Task: task}, "I can meet on Sunday."); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("unexpected model requests", calls.Load())
	}
}

func TestExpressionHTTPIntegration(t *testing.T) {
	store, root := integrationStore(t)
	ctx := context.Background()
	guest, _ := newOpaqueToken()
	owner := "guest:" + tokenHash(guest)
	defer store.DB.ExecContext(ctx, `DELETE FROM expression_practices WHERE owner_key=$1`, owner)
	var calls atomic.Int32
	var fail atomic.Bool
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if fail.Load() {
			w.WriteHeader(500)
			return
		}
		var body struct{ Messages []struct{ Content string } }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Messages[0].Content == expressionTaskPrompt {
			writeExpressionModel(w, expressionTaskFixture())
			return
		}
		var data struct {
			LearnerText string `json:"learnerText"`
		}
		_ = json.Unmarshal([]byte(body.Messages[1].Content), &data)
		writeExpressionModel(w, expressionFeedbackFixture(data.LearnerText))
	}))
	defer model.Close()
	config := Config{DataRoot: root, DeepSeekKey: "test-key", DeepSeekBase: model.URL}
	server := NewServer(config, store, &Generator{Config: config, Content: &Content{}})
	handler := server.Handler()
	call := func(method, path, token string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Guest-Token", token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	input := ExpressionInput{RequestID: NewID(), Topic: "travel", Level: "B1", Provider: "deepseek", Language: "en"}
	created := call("POST", "/expression", guest, input)
	if created.Code != 201 {
		t.Fatal(created.Code, created.Body.String())
	}
	var practice ExpressionPractice
	if err := json.Unmarshal(created.Body.Bytes(), &practice); err != nil {
		t.Fatal(err)
	}
	if practice.Task == nil || practice.Feedback != nil || practice.Answer != "" {
		t.Fatal("answer leaked before writing", practice)
	}
	if repeated := call("POST", "/expression", guest, input); repeated.Code != 200 || calls.Load() != 1 {
		t.Fatal("creation retry called model again", repeated.Code, calls.Load())
	}
	other, _ := newOpaqueToken()
	if foreign := call("GET", "/expression/"+practice.ID, other, nil); foreign.Code != 404 {
		t.Fatal("foreign scene was accessible", foreign.Code)
	}
	if foreign := call("POST", "/expression/"+practice.ID+"/feedback", other, map[string]string{"text": "Hello."}); foreign.Code != 404 {
		t.Fatal("foreign feedback allowed", foreign.Code)
	}
	answer := "I can meet on Sunday."
	for range 2 {
		result := call("POST", "/expression/"+practice.ID+"/feedback", guest, map[string]string{"text": "  " + answer + "  "})
		if result.Code != 200 {
			t.Fatal(result.Code, result.Body.String())
		}
		_ = json.Unmarshal(result.Body.Bytes(), &practice)
		if practice.ReviewCount != 1 || practice.Answer != answer {
			t.Fatal("feedback retry changed result", practice)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("feedback retry called model again")
	}
	fail.Store(true)
	result := call("POST", "/expression/"+practice.ID+"/feedback", guest, map[string]string{"text": "I can meet on Monday."})
	if result.Code != 502 {
		t.Fatal("failed AI feedback returned success", result.Code)
	}
	loaded, err := store.GetExpression(ctx, practice.ID, owner)
	if err != nil || loaded.Answer != answer || loaded.ReviewCount != 1 {
		t.Fatal("failure overwrote saved writing", err, loaded)
	}
	fail.Store(false)
	for _, day := range []string{"Monday", "Tuesday", "Wednesday", "Thursday"} {
		result = call("POST", "/expression/"+practice.ID+"/feedback", guest, map[string]string{"text": "I can meet on " + day + "."})
		if result.Code != 200 {
			t.Fatal("revision failed", result.Code, result.Body.String())
		}
	}
	result = call("POST", "/expression/"+practice.ID+"/feedback", guest, map[string]string{"text": "I can meet on Friday."})
	if result.Code != 429 {
		t.Fatal("review limit ignored", result.Code)
	}
	result = call("POST", "/expression/"+practice.ID+"/feedback", guest, map[string]string{"text": "I can meet on Thursday."})
	if result.Code != 200 {
		t.Fatal("completed feedback could not be retried at limit", result.Code)
	}
	if _, err = store.DB.ExecContext(ctx, `UPDATE expression_practices SET expires_at=now()-interval '1 second' WHERE id=$1`, practice.ID); err != nil {
		t.Fatal(err)
	}
	if expired := call("GET", "/expression/"+practice.ID, guest, nil); expired.Code != 410 {
		t.Fatal("expired scene remained accessible", expired.Code)
	}
	preview, err := store.Cleanup(ctx, 100, 100, true)
	if err != nil || preview.Expressions < 1 {
		t.Fatal("expression cleanup preview failed", preview, err)
	}
	if _, err = store.Cleanup(ctx, 100, 100, false); err != nil {
		t.Fatal(err)
	}
	if deleted := call("GET", "/expression/"+practice.ID, guest, nil); deleted.Code != 404 {
		t.Fatal("expired writing was not cleaned up", deleted.Code)
	}
}

func TestExpressionLockAndQuotaIntegration(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	owner := "expression-quota-test:" + NewID()
	defer store.DB.ExecContext(ctx, `DELETE FROM expression_practices WHERE owner_key=$1`, owner)
	api := NewServer(Config{}, store, &Generator{})
	defer api.StopAIQueue()
	defer store.DB.Exec("DELETE FROM ai_jobs WHERE owner_key IN ($1,$2)", owner, owner+":other")
	job := aiJob{Owner: owner, Kind: "expression", Resource: "expression:" + owner, Input: aiInput{Scene: &ExpressionInput{RequestID: NewID()}}}
	id, dup, err := api.enqueueAI(ctx, job)
	if err != nil || dup {
		t.Fatal(err)
	}
	job.Input.Scene.RequestID = NewID()
	if _, _, e := api.enqueueAI(ctx, job); errorStatus(e) != 409 {
		t.Fatal("concurrent scene for the same owner allowed", e)
	}
	other := job
	other.Owner += ":other"
	other.Resource += ":other"
	if _, _, e := api.enqueueAI(ctx, other); e != nil {
		t.Fatal("unrelated learner was blocked", e)
	}
	claimed, e := api.claimAI(ctx)
	if e != nil || claimed == nil || claimed.ID != id {
		t.Fatal("failed claiming oldest job", e)
	}
	if e = api.finishAI(ctx, *claimed, "", 0, &APIError{Status: 502, Message: "test"}); e != nil {
		t.Fatal(e)
	}
	if _, dup, e := api.enqueueAI(ctx, job); e != nil || dup {
		t.Fatal("owner lock was not released", e)
	}
	input := ExpressionInput{Topic: "travel", Provider: "deepseek", Level: "B1", Language: "en"}
	var last *ExpressionPractice
	for range 20 {
		input.RequestID = NewID()
		last, err = store.reserveExpression(ctx, owner, input)
		if err != nil {
			t.Fatal("quota rejected an allowed request", err)
		}
	}
	retry, err := store.reserveExpression(ctx, owner, input)
	if err != nil || retry.ID != last.ID {
		t.Fatal("quota blocked an idempotent retry", err)
	}
	input.RequestID = NewID()
	if _, err = store.reserveExpression(ctx, owner, input); errorStatus(err) != 429 {
		t.Fatal("new request exceeded the daily scene quota", err)
	}
}

func TestExpressionRequiresVocabularyForBuiltInTopics(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeExpressionModel(w, expressionTaskFixture())
	}))
	defer model.Close()
	g := Generator{Config: Config{DeepSeekKey: "test", DeepSeekBase: model.URL}, Vocabulary: vocabularyCatalog{
		"travel": {"intermediate": {{Scene: "travel", Book: "intermediate", Unit: 47, Words: []string{"boarding pass"}}}},
	}}
	input := ExpressionInput{Topic: "travel", Level: "B1", Provider: "deepseek", Language: "en"}
	if _, err := g.expressionTask(context.Background(), input); errorStatus(err) != 502 {
		t.Fatalf("unrelated task was accepted: %v", err)
	}
	input.Topic, input.CustomTopic = "custom", "travel with a friend"
	if _, err := g.expressionTask(context.Background(), input); err != nil {
		t.Fatal(err)
	}
}
