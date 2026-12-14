package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func aiPost(t *testing.T, h http.Handler, path, guest string, body any, want int) string {
	t.Helper()
	r := httptest.NewRequest("POST", "/api/v1/"+path, bytes.NewBufferString(jsonValue(body)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Prefer", "respond-async")
	r.Header.Set("X-Guest-Token", guest)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("POST %s: got %d, want %d, %s", path, w.Code, want, w.Body.String())
	}
	var v struct{ JobID, Code string }
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if want == 202 && (!validID(v.JobID) || w.Header().Get("Retry-After") == "") {
		t.Fatal("missing async ticket", w.Body.String())
	}
	if want == 429 && (v.Code != "AI_QUEUE_FULL" || w.Header().Get("Retry-After") == "") {
		t.Fatal("missing queue overload signal")
	}
	return v.JobID
}

func awaitAI(t *testing.T, h http.Handler, guest, id string, status int) []byte {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		req := httptest.NewRequest("GET", "/api/ai/jobs/"+id, nil)
		req.Header.Set("X-Guest-Token", guest)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code == status {
			return w.Body.Bytes()
		}
		if w.Code != 202 {
			t.Fatalf("unexpected task result %d %s", w.Code, w.Body.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("AI job did not finish")
	return nil
}

func TestAIQueueMixedLoadOnOneDBConnection(t *testing.T) {
	store, _ := integrationStore(t)
	store.DB.SetMaxOpenConns(1)
	ctx := context.Background()
	first, _ := newOpaqueToken()
	second, _ := newOpaqueToken()
	owner, other := "guest:"+tokenHash(first), "guest:"+tokenHash(second)
	cleanupBillingOwner(t, store, owner, other)
	defer store.DB.Exec("DELETE FROM expression_practices WHERE owner_key=$1", other)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var drafts, scenes atomic.Int32
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		if input.Messages[0].Content == expressionTaskPrompt {
			scenes.Add(1)
			writeExpressionModel(w, expressionTaskFixture())
			return
		}
		drafts.Add(1)
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		i := parseDraft(t, input.Messages[1].Content).index()
		writeAI(t, w, generationFixtureQuestions(i, i+1))
	}))
	defer model.Close()
	cfg := Config{AIConcurrency: 1, AIQueueCapacity: 2, DeepSeekKey: "test", DeepSeekBase: model.URL}
	makeAPI := func() *Server {
		return NewServer(cfg, store, &Generator{Content: generationFixtureContent(), Config: cfg, Client: model.Client()})
	}
	a, b := makeAPI(), makeAPI()
	defer a.StopAIQueue()
	defer b.StopAIQueue()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	h, peer := a.Handler(), b.Handler()
	input := trialInput(3)
	quote := func() BillingQuote {
		var q BillingQuote
		if err := json.Unmarshal(billingTestCall(t, h, "billing/quotes", input, "", first, 201), &q); err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := quote()
	ticket := aiPost(t, h, "training", first, trialCreate(input, q.ID), 202)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("worker failed to start")
	}
	check, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if err := store.DB.PingContext(check); err != nil {
		t.Fatal("model pinned the only database connection", err)
	}
	if id := aiPost(t, peer, "training", first, trialCreate(input, q.ID), 202); id != ticket {
		t.Fatal("duplicate ticket")
	}
	billingTestCall(t, peer, "ai/jobs/"+ticket, nil, "", second, 404)
	scene := ExpressionInput{RequestID: NewID(), Topic: "travel", Level: "B1", Provider: "deepseek", Language: "en"}
	next := aiPost(t, peer, "expression", second, scene, 202)
	extra := quote()
	aiPost(t, h, "training", first, trialCreate(input, extra.ID), 429)
	var reserved bool
	if err := store.DB.QueryRow("SELECT EXISTS(SELECT 1 FROM billing_runs WHERE id=$1)", extra.ID).Scan(&reserved); err != nil || reserved {
		t.Fatal("queue rejection reserved credits", err)
	}
	if jobs := billingTestCall(t, h, "ai/jobs/"+next, nil, "", second, 202); !strings.Contains(string(jobs), "queued") || scenes.Load() != 0 {
		t.Fatal("second replica bypassed model limit", string(jobs))
	}
	close(release)
	got := awaitAI(t, peer, first, ticket, 201)
	if !strings.Contains(string(got), q.SessionID) || strings.Contains(string(got), "generationPlan") {
		t.Fatal("bad training response")
	}
	awaitAI(t, h, second, next, 201)
	if drafts.Load() != 3 || scenes.Load() != 1 {
		t.Fatal("duplicate generation", drafts.Load(), scenes.Load())
	}
	var count int
	if err := store.DB.QueryRow("SELECT count(*) FROM ai_jobs WHERE id IN ($1,$2) AND state='done' AND payload IS NULL", ticket, next).Scan(&count); err != nil || count != 2 {
		t.Fatal("terminal tasks retained their input", count, err)
	}
}

func TestAIQueueRestartsAfterCommitWithoutCallingProviderAgain(t *testing.T) {
	store, _ := integrationStore(t)
	guest, _ := newOpaqueToken()
	owner := "guest:" + tokenHash(guest)
	ctx := context.Background()
	defer store.DB.Exec("DELETE FROM ai_jobs WHERE owner_key=$1", owner)
	defer store.DB.Exec("DELETE FROM expression_practices WHERE owner_key=$1", owner)
	cfg := Config{AIConcurrency: 1}
	api := NewServer(cfg, store, &Generator{})
	input := ExpressionInput{RequestID: NewID(), Topic: "travel", Level: "B1", Provider: "deepseek", Language: "en"}
	id, _, err := api.enqueueAI(ctx, aiJob{Kind: "expression", Owner: owner, Resource: "expression:" + owner, Input: aiInput{Scene: &input}})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := api.claimAI(ctx)
	if err != nil || claimed == nil || claimed.ID != id {
		t.Fatal("could not claim scene", err)
	}
	practice, err := store.reserveExpression(ctx, owner, input)
	if err != nil {
		t.Fatal(err)
	}
	practice.Task = ptrTask(expressionTaskFixture())
	if err = store.saveExpressionTask(ctx, practice); err != nil {
		t.Fatal(err)
	}
	// Simulate a process crash after saving the scene, before marking the job done.
	api.StopAIQueue()
	if _, err = store.DB.Exec("UPDATE ai_jobs SET lease_until=now()-interval '1 second' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	restarted := NewServer(cfg, store, &Generator{})
	restarted.StartAIQueue()
	defer restarted.StopAIQueue()
	got := awaitAI(t, restarted.Handler(), guest, id, 200)
	if !strings.Contains(string(got), practice.ID) {
		t.Fatal("lost committed resource")
	}
	if err = api.finishAI(ctx, *claimed, "", 0, context.Canceled); err != nil {
		t.Fatal(err)
	}
	billingTestCall(t, restarted.Handler(), "ai/jobs/"+id, nil, "", guest, 200)
}

func TestAIQueueShutdownResumesSameReservation(t *testing.T) {
	store, _ := integrationStore(t)
	guest, _ := newOpaqueToken()
	cleanupBillingOwner(t, store, "guest:"+tokenHash(guest))
	started := make(chan struct{})
	var first atomic.Bool
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if first.CompareAndSwap(false, true) {
			close(started)
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("worker didn't cancel its model call")
			}
			return
		}
		writeAI(t, w, draftFixture(t, r))
	}))
	defer model.Close()
	cfg := Config{AIConcurrency: 1, DeepSeekKey: "test", DeepSeekBase: model.URL}
	g := &Generator{Content: generationFixtureContent(), Config: cfg, Client: model.Client()}
	api := NewServer(cfg, store, g)
	defer api.StopAIQueue()
	h := api.Handler()
	input := trialInput(3)
	var q BillingQuote
	if err := json.Unmarshal(billingTestCall(t, h, "billing/quotes", input, "", guest, 201), &q); err != nil {
		t.Fatal(err)
	}
	ticket := aiPost(t, h, "training", guest, trialCreate(input, q.ID), 202)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("did not reach model")
	}
	api.StopAIQueue()
	if got := billingTestCall(t, h, "ai/jobs/"+ticket, nil, "", guest, 202); !strings.Contains(string(got), "queued") {
		t.Fatal("aborted work wasn't requeued", string(got))
	}
	next := NewServer(cfg, store, g)
	next.StartAIQueue()
	defer next.StopAIQueue()
	got := awaitAI(t, next.Handler(), guest, ticket, 201)
	if !strings.Contains(string(got), q.SessionID) {
		t.Fatal("session changed across restart")
	}
	var reserves, releases int
	if err := store.DB.QueryRow("SELECT count(*) FILTER (WHERE kind='reserve'), count(*) FILTER (WHERE kind='release') FROM billing_ledger WHERE run_id=$1", q.ID).Scan(&reserves, &releases); err != nil || reserves != 1 || releases != 0 {
		t.Fatal("reservation was lost or duplicated", reserves, releases, err)
	}
}

func TestAIQueueGuestLoginBetweenClaimAndSceneReservation(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	guest, _ := newOpaqueToken()
	owner := "guest:" + tokenHash(guest)
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeExpressionModel(w, expressionTaskFixture())
	}))
	defer model.Close()
	cfg := Config{DeepSeekKey: "test", DeepSeekBase: model.URL}
	api := NewServer(cfg, store, &Generator{Config: cfg, Client: model.Client()})
	defer api.StopAIQueue()
	defer store.DB.Exec("DELETE FROM ai_jobs WHERE owner_key=$1", owner)
	input := ExpressionInput{RequestID: NewID(), Topic: "travel", Level: "B1", Provider: "deepseek", Language: "en"}
	id, _, err := api.enqueueAI(ctx, aiJob{Kind: "expression", Owner: owner, Resource: "expression:" + owner, Input: aiInput{Scene: &input}})
	if err != nil {
		t.Fatal(err)
	}
	job, err := api.claimAI(ctx)
	if err != nil || job == nil || job.ID != id {
		t.Fatal("scene was not claimed", err)
	}
	user, token, _, err := api.Auth.authenticate(ctx, learnerSession, "register", "ai-"+NewID()+"@example.test", "test-password", "Queue test", guest)
	if err != nil {
		t.Fatal(err)
	}
	defer store.DB.Exec("DELETE FROM app_users WHERE id=$1", user.ID)
	defer store.DB.Exec("DELETE FROM ai_jobs WHERE owner_key=$1", "user:"+user.ID)
	defer store.DB.Exec("DELETE FROM expression_practices WHERE owner_key IN ($1,$2)", owner, "user:"+user.ID)
	api.executeAI(*job)
	h := api.Handler()
	billingTestCall(t, h, "ai/jobs/"+id, nil, "", guest, 404)
	data := billingTestCall(t, h, "ai/jobs/"+id, nil, token, "", 201)
	if !strings.Contains(string(data), input.RequestID) {
		t.Fatal("login lost the requested scene")
	}
}
