package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTokenUsageCostIncludesCacheWithoutDoubleCounting(t *testing.T) {
	input, cached, output := int64(2000000), int64(200000), int64(8000000)
	price := BillingPrice{Model: "test-model", InputRate: &input, CachedRate: &cached, OutputRate: &output}
	for _, raw := range []string{
		`{"prompt_tokens":1000,"completion_tokens":100,"prompt_cache_hit_tokens":200,"prompt_cache_miss_tokens":800}`,
		`{"prompt_tokens":1000,"completion_tokens":100,"prompt_tokens_details":{"cached_tokens":200}}`,
	} {
		p, c, o, cost := tokenUsageCost(json.RawMessage(raw), price, "test-model")
		if p == nil || *p != 1000 || *c != 200 || *o != 100 || cost == nil || *cost != 2440 {
			t.Fatalf("incorrect cache calculation: %v %v %v %v", p, c, o, cost)
		}
		_, _, _, cost = tokenUsageCost(json.RawMessage(raw), price, "another-model")
		if cost != nil {
			t.Fatal("a different model was priced using unrelated rates")
		}
	}
	for _, raw := range []string{`{}`, `null`, `{"prompt_tokens":100,"completion_tokens":10,"prompt_cache_hit_tokens":200}`} {
		p, _, _, cost := tokenUsageCost(json.RawMessage(raw), price, "test-model")
		if p != nil || cost != nil {
			t.Fatal("missing or inconsistent usage was silently priced", raw)
		}
	}
	if total := trialCredits([]int{2, 4, 6, 8, 10}, 12); total != 24 {
		t.Fatal("tail batch was mispriced", total)
	}
}

func billingTestCall(t *testing.T, h http.Handler, path string, body any, token, guest string, want int) []byte {
	t.Helper()
	method := "GET"
	var raw []byte
	if body != nil {
		method = "POST"
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, "/api/v1/"+path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if guest != "" {
		r.Header.Set("X-Guest-Token", guest)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	return w.Body.Bytes()
}
func billingTestAI(t *testing.T, w http.ResponseWriter, questions []wireQuestion) {
	t.Helper()
	recorder := httptest.NewRecorder()
	writeAI(t, recorder, questions)
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	response["usage"] = map[string]any{"prompt_tokens": 1000, "prompt_cache_hit_tokens": 200, "prompt_cache_miss_tokens": 800, "completion_tokens": 100}
	_ = json.NewEncoder(w).Encode(response)
}
func cleanupBillingOwner(t *testing.T, store *Store, owners ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, owner := range owners {
			// Sessions no longer own reusable content. Drop this test's fixtures
			// only when there are no remaining references from another session.
			var ids string
			if err := store.DB.QueryRow(`SELECT COALESCE(json_agg(u.library_id),'[]')
               FROM question_library_uses u JOIN training_sessions s ON s.id=u.session_id
               WHERE s.owner_key=$1 AND u.source='generated'`, owner).Scan(&ids); err != nil {
				t.Error(err)
			}
			for _, statement := range []string{
				"DELETE FROM ai_jobs WHERE owner_key=$1",
				"DELETE FROM billing_usage WHERE run_id IN (SELECT id FROM billing_runs WHERE owner_key=$1)",
				"DELETE FROM billing_ledger WHERE owner_key=$1",
				"DELETE FROM billing_runs WHERE owner_key=$1",
				"DELETE FROM billing_quotes WHERE owner_key=$1",
				"DELETE FROM training_sessions WHERE owner_key=$1",
			} {
				if _, err := store.DB.Exec(statement, owner); err != nil {
					t.Error(err)
				}
			}
			if ids != "" {
				if _, err := store.DB.Exec(`DELETE FROM question_library l WHERE l.id IN (SELECT jsonb_array_elements_text($1::jsonb))
                    AND NOT EXISTS(SELECT 1 FROM question_library_uses u WHERE u.library_id=l.id)`, ids); err != nil {
					t.Error(err)
				}
			}
		}
	})
}
func trialInput(count int) TrainingInput {
	return TrainingInput{RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "life", Scenes: []string{"life"}, Provider: "deepseek", Count: count, TimeZone: "UTC"}
}
func trialCreate(input TrainingInput, quoteID string) any {
	return struct {
		TrainingInput
		QuoteID string `json:"quoteId"`
	}{input, quoteID}
}

func TestTrialBillingLocksPricesSettlesBatchesAndMovesGuestHistory(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	var calls atomic.Int32
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			billingTestAI(t, w, nil)
			return
		}
		billingTestAI(t, w, draftFixture(t, r))
	}))
	defer model.Close()
	cfg := Config{DeepSeekKey: "test-key", DeepSeekBase: model.URL, DeepSeekModel: "billing-" + NewID()}
	server := NewServer(cfg, store, &Generator{Content: generationFixtureContent(), Config: cfg, Client: model.Client()})
	h := server.Handler()
	guest, _ := newOpaqueToken()
	guestOwner := "guest:" + tokenHash(guest)
	user, learner, _, err := server.Auth.authenticate(ctx, learnerSession, "register", "billing-"+NewID()+"@example.test", "test-password", "计费测试", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = store.DB.Exec("DELETE FROM billing_prices WHERE model=$1", cfg.DeepSeekModel)
		_, _ = store.DB.Exec("DELETE FROM app_users WHERE id=$1", user.ID)
	})
	cleanupBillingOwner(t, store, guestOwner, "user:"+user.ID)
	if err = store.SetAdminAccess(ctx, user.Email, true); err != nil {
		t.Fatal(err)
	}
	_, admin, _, err := server.Auth.authenticate(ctx, adminSession, "login", user.Email, "test-password", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"billing/overview", "billing/prices", "billing/ledger", "billing/usage"} {
		billingTestCall(t, h, "admin/"+path, nil, "", "", 401)
		billingTestCall(t, h, "admin/"+path, nil, learner, "", 401)
	}
	billingTestCall(t, h, "billing/account", nil, admin, "", 401)
	var prices struct{ Items []BillingPrice }
	if err = json.Unmarshal(billingTestCall(t, h, "admin/billing/prices", nil, admin, "", 200), &prices); err != nil {
		t.Fatal(err)
	}
	current := prices.Items[0]
	var initial BillingPrice
	publish := map[string]any{"previousId": current.ID, "provider": "deepseek", "batchPrices": []int{2, 4, 6, 8, 10}, "currency": "CNY", "inputRateMicros": 2000000, "cachedRateMicros": 200000, "outputRateMicros": 8000000, "note": "测试费率"}
	if err = json.Unmarshal(billingTestCall(t, h, "admin/billing/prices", publish, admin, "", 201), &initial); err != nil {
		t.Fatal(err)
	}
	billingTestCall(t, h, "admin/billing/prices", publish, admin, "", 409)
	input := trialInput(7)
	var quote BillingQuote
	if err = json.Unmarshal(billingTestCall(t, h, "billing/quotes", input, "", guest, 201), &quote); err != nil {
		t.Fatal(err)
	}
	if quote.MaxCredits != 14 || quote.PriceID != initial.ID || quote.Model != cfg.DeepSeekModel {
		t.Fatal("incorrect quote", quote)
	}
	// A newly published version must not change the confirmed quote.
	publish["previousId"] = initial.ID
	publish["batchPrices"] = []int{3, 7, 12, 17, 22}
	publish["inputRateMicros"] = 3000000
	publish["cachedRateMicros"] = 500000
	publish["outputRateMicros"] = 10000000
	billingTestCall(t, h, "admin/billing/prices", publish, admin, "", 201)
	var session Session
	if err = json.Unmarshal(billingTestCall(t, h, "training", trialCreate(input, quote.ID), "", guest, 201), &session); err != nil {
		t.Fatal(err)
	}
	if session.Billing == nil || session.Billing.Settled != 10 || session.Billing.Held != 4 || calls.Load() != 3 {
		t.Fatal("initial batch did not settle exactly once", session.Billing, calls.Load())
	}
	billingTestCall(t, h, "training", trialCreate(input, quote.ID), "", guest, 201)
	if calls.Load() != 3 {
		t.Fatal("retry generated or charged another session")
	}
	billingTestCall(t, h, "training", trialCreate(trialInput(8), quote.ID), "", guest, 409)
	for range 2 {
		billingTestCall(t, h, "training/"+session.ID+"/billing/cancel", map[string]any{}, "", guest, 200)
	}
	billingTestCall(t, h, "training", trialCreate(input, quote.ID), "", guest, 201)
	if calls.Load() != 3 {
		t.Fatal("retrying a saved but paused training generated a second session")
	}
	billingTestCall(t, h, "training/"+session.ID+"/refill", map[string]any{"generatedCount": 5}, "", guest, 200)
	if calls.Load() != 3 {
		t.Fatal("released budget triggered model generation without confirmation")
	}
	var tail BillingQuote
	if err = json.Unmarshal(billingTestCall(t, h, "billing/quotes", map[string]string{"sessionId": session.ID}, "", guest, 201), &tail); err != nil {
		t.Fatal(err)
	}
	if tail.MaxCredits != 7 || tail.QuestionCount != 2 {
		t.Fatal("tail batch was not requoted", tail)
	}
	early := billingTestCall(t, h, "training/"+session.ID+"/refill", map[string]any{"generatedCount": 5, "quoteId": tail.ID}, "", guest, 200)
	if err = json.Unmarshal(early, &session); err != nil {
		t.Fatal(err)
	}
	if session.Billing.NeedsConfirmation || session.Billing.Held != 7 || calls.Load() != 3 {
		t.Fatal("early confirmation generated unnecessary questions", session.Billing, calls.Load())
	}
	for _, q := range session.Questions[:3] {
		billingTestCall(t, h, "training/"+session.ID+"/answer", map[string]any{"questionId": q.ID, "choice": 0}, "", guest, 200)
	}
	if err = json.Unmarshal(billingTestCall(t, h, "training/"+session.ID+"/refill", map[string]any{"generatedCount": 5, "quoteId": tail.ID}, "", guest, 201), &session); err != nil {
		t.Fatal(err)
	}
	if session.Billing.Settled != 17 || session.Billing.Held != 0 || session.Billing.Released != 4 || session.Billing.NeedsConfirmation {
		t.Fatal("resume settlement was inconsistent", session.Billing)
	}
	billingTestCall(t, h, "training/"+session.ID+"/refill", map[string]any{"generatedCount": 5, "quoteId": tail.ID}, "", guest, 200)
	if calls.Load() != 4 {
		t.Fatal("duplicate refill called model")
	}
	var consumed, reserved, released int
	if err = store.DB.QueryRow(`SELECT COALESCE(SUM(credits) FILTER(WHERE kind='consume'),0),COALESCE(SUM(credits) FILTER(WHERE kind='reserve'),0),COALESCE(SUM(credits) FILTER(WHERE kind='release'),0) FROM billing_ledger WHERE session_id=$1`, session.ID).Scan(&consumed, &reserved, &released); err != nil {
		t.Fatal(err)
	}
	if consumed != 17 || reserved != 21 || released != 4 {
		t.Fatal("trial ledger did not reconcile", consumed, reserved, released)
	}
	var cost, attempts, delivered int
	if err = store.DB.QueryRow("SELECT SUM(cost_micros),COUNT(*),COUNT(*) FILTER(WHERE delivered) FROM billing_usage WHERE session_id=$1", session.ID).Scan(&cost, &attempts, &delivered); err != nil {
		t.Fatal(err)
	}
	if cost != 15200 || attempts != 7 || delivered != 6 {
		t.Fatal("retry costs were lost or cache was double-counted", cost, attempts, delivered)
	}
	var reviews int
	if err := store.DB.QueryRow("SELECT COUNT(*) FROM billing_usage WHERE session_id=$1 AND purpose='review'", session.ID).Scan(&reviews); err != nil || reviews != 3 {
		t.Fatal("independent review usage was not recorded", reviews, err)
	}
	var overview struct {
		Costs []struct {
			Model    string
			Cost     int `json:"costMicros"`
			Unpriced int
		}
	}
	if err = json.Unmarshal(billingTestCall(t, h, "admin/billing/overview?days=7", nil, admin, "", 200), &overview); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range overview.Costs {
		if item.Model == cfg.DeepSeekModel {
			found = true
			if item.Cost != 15200 || item.Unpriced != 0 {
				t.Fatal("cost report is wrong", item)
			}
		}
	}
	if !found {
		t.Fatal("model cost missing from report")
	}
	// Learner login merges trial history. Admin login uses its independent scope.
	if _, _, _, err = server.Auth.authenticate(ctx, learnerSession, "login", user.Email, "test-password", "", guest); err != nil {
		t.Fatal(err)
	}
	var account struct {
		Settled int `json:"settledCredits"`
		Held    int `json:"heldCredits"`
	}
	if err = json.Unmarshal(billingTestCall(t, h, "billing/account", nil, learner, "", 200), &account); err != nil {
		t.Fatal(err)
	}
	if account.Settled != 17 || account.Held != 0 {
		t.Fatal("guest trial history was lost", account)
	}
	var ledger struct{ Items []billingLedgerItem }
	if err = json.Unmarshal(billingTestCall(t, h, "billing/ledger", nil, learner, "", 200), &ledger); err != nil {
		t.Fatal(err)
	}
	for _, item := range ledger.Items {
		if item.SessionState != "ready" {
			t.Fatal("delivered session was not linked", item)
		}
	}
	if len(ledger.Items) != 5 {
		t.Fatal("duplicate or lost ledger entries", len(ledger.Items))
	}
	billingTestCall(t, h, "training/"+session.ID, nil, learner, "", 200)
	billingTestCall(t, h, "billing/ledger?page=0", nil, learner, "", 400)
}

func TestTrialBillingFailureReleasesAllAndQuoteRetriesAreSerialized(t *testing.T) {
	store, _ := integrationStore(t)
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	model := aiTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if call == 1 {
			close(started)
			<-release
		}
		billingTestAI(t, w, draftFixture(t, r))
	}))
	defer model.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	cfg := Config{DeepSeekKey: "test-key", DeepSeekBase: model.URL, DeepSeekModel: "concurrent-" + NewID()}
	server := NewServer(cfg, store, &Generator{Content: generationFixtureContent(), Config: cfg, Client: model.Client()})
	h := server.Handler()
	guest, _ := newOpaqueToken()
	cleanupBillingOwner(t, store, "guest:"+tokenHash(guest))
	input := trialInput(3)
	var quote BillingQuote
	if err := json.Unmarshal(billingTestCall(t, h, "billing/quotes", input, "", guest, 201), &quote); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(trialCreate(input, quote.ID))
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r := httptest.NewRequest("POST", "/api/v1/training", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Guest-Token", guest)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		result <- w
	}()
	select {
	case <-started:
	case failed := <-result:
		t.Fatal(failed.Code, failed.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("model generation did not start")
	}
	billingTestCall(t, h, "training", trialCreate(input, quote.ID), "", guest, 409)
	close(release)
	first := <-result
	if first.Code != 201 {
		t.Fatal(first.Code, first.Body.String())
	}
	billingTestCall(t, h, "training", trialCreate(input, quote.ID), "", guest, 201)
	if calls.Load() != 1 {
		t.Fatal("concurrent confirmation generated twice")
	}
	// All individual validation attempts fail for the next operation.
	server.Generator.Client = &http.Client{Transport: billingInvalidTransport{t: t}}
	var failedQuote BillingQuote
	if err := json.Unmarshal(billingTestCall(t, h, "billing/quotes", input, "", guest, 201), &failedQuote); err != nil {
		t.Fatal(err)
	}
	billingTestCall(t, h, "training", trialCreate(input, failedQuote.ID), "", guest, 502)
	var held, spent, released int
	if err := store.DB.QueryRow("SELECT remaining_credits,settled_credits,released_credits FROM billing_runs WHERE id=$1", failedQuote.ID).Scan(&held, &spent, &released); err != nil {
		t.Fatal(err)
	}
	if held != 0 || spent != 0 || released != 6 {
		t.Fatal("failed operation retained or consumed trial credits", held, spent, released)
	}
	billingTestCall(t, h, "training", trialCreate(input, failedQuote.ID), "", guest, 409)
}

type billingInvalidTransport struct{ t *testing.T }

func (b billingInvalidTransport) RoundTrip(*http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	billingTestAI(b.t, w, nil)
	return w.Result(), nil
}

func TestTrialQuoteExpiryOwnershipAndInputBinding(t *testing.T) {
	store, _ := integrationStore(t)
	cfg := Config{}
	server := NewServer(cfg, store, &Generator{Content: generationFixtureContent()})
	guest, _ := newOpaqueToken()
	other, _ := newOpaqueToken()
	cleanupBillingOwner(t, store, "guest:"+tokenHash(guest), "guest:"+tokenHash(other))
	input := trialInput(3)
	h := server.Handler()
	var quote BillingQuote
	if err := json.Unmarshal(billingTestCall(t, h, "billing/quotes", input, "", guest, 201), &quote); err != nil {
		t.Fatal(err)
	}
	billingTestCall(t, h, "training", trialCreate(input, quote.ID), "", other, 404)
	if _, err := store.DB.Exec("UPDATE billing_quotes SET expires_at=now()-interval '1 second' WHERE id=$1", quote.ID); err != nil {
		t.Fatal(err)
	}
	billingTestCall(t, h, "training", trialCreate(input, quote.ID), "", guest, 409)
	var count int
	if err := store.DB.QueryRow("SELECT COUNT(*) FROM billing_runs WHERE id=$1", quote.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("expired quote reserved credits", count, err)
	}
	var active BillingQuote
	if err := json.Unmarshal(billingTestCall(t, h, "billing/quotes", input, "", guest, 201), &active); err != nil {
		t.Fatal(err)
	}
	if _, err := store.startBillingRun(context.Background(), active.ID, "guest:"+tokenHash(guest), input, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.Exec("UPDATE billing_runs SET expires_at=now()-interval '1 second' WHERE id=$1", active.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		billingTestCall(t, h, "billing/account", nil, "", guest, 200)
	}
	if err := store.DB.QueryRow("SELECT COUNT(*) FROM billing_ledger WHERE run_id=$1 AND kind='release'", active.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal("expired reservation release was not idempotent", count, err)
	}
	free := input
	free.Provider = "bank"
	body := billingTestCall(t, h, "billing/quotes", free, "", guest, 200)
	if !strings.Contains(string(body), `"mode":"free"`) {
		t.Fatal("question bank is not free", string(body))
	}
}
