package grammar

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestUnlimitedResumeUsesDatabaseEntitlementAndPreservesAnswers(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			billingTestAI(t, w, generationFixtureQuestions(0, 5))
		case 2, 3:
			billingTestAI(t, w, nil)
		default:
			billingTestAI(t, w, generationFixtureQuestions(5, 7))
		}
	}))
	defer model.Close()
	cfg := Config{DeepSeekKey: "test-key", DeepSeekBase: model.URL, DeepSeekModel: "resume-" + NewID()}
	server := NewServer(cfg, store, &Generator{Content: generationFixtureContent(), Config: cfg, Client: model.Client()})
	user, token, _, err := server.Auth.authenticate(ctx, learnerSession, "register", "resume-"+NewID()+"@example.test", "test-password", "恢复训练测试", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = store.DB.Exec("DELETE FROM app_users WHERE id=$1", user.ID) })
	cleanupBillingOwner(t, store, "user:"+user.ID)
	if err = store.SetUnlimitedCredits(ctx, user.Email, true); err != nil {
		t.Fatal(err)
	}
	h := server.Handler()
	var session Session
	decode := func(raw []byte) {
		t.Helper()
		if err := json.Unmarshal(raw, &session); err != nil {
			t.Fatal(err)
		}
	}
	decode(billingTestCall(t, h, "training", trialInput(7), token, "", 201))
	path := "training/" + session.ID
	if session.Billing == nil || !session.Billing.UnlimitedCredits || calls.Load() != 1 {
		t.Fatal("session did not reflect the database entitlement", session.Billing)
	}
	// Older sessions can have an account owner without the optional user_id link.
	// Ownership, already checked by GetSession, remains the authoritative identity.
	if _, err = store.DB.ExecContext(ctx, "UPDATE training_sessions SET user_id=NULL WHERE id=$1", session.ID); err != nil {
		t.Fatal(err)
	}
	decode(billingTestCall(t, h, path+"/billing/cancel", map[string]any{}, token, "", 200))
	if !session.Billing.NeedsConfirmation || !session.Billing.UnlimitedCredits {
		t.Fatal("explicit pause or the legacy session entitlement was lost")
	}
	// Normal prefetch leaves a paused training with a full buffer untouched.
	decode(billingTestCall(t, h, path+"/refill", map[string]any{"generatedCount": 5}, token, "", 200))
	if calls.Load() != 1 || !session.Billing.NeedsConfirmation {
		t.Fatal("prefetch resumed a paused training")
	}
	// Explicit resume can establish a zero-credit run before the buffer runs low.
	decode(billingTestCall(t, h, path+"/refill", map[string]any{"generatedCount": 5, "resume": true}, token, "", 200))
	if calls.Load() != 1 || session.Billing.NeedsConfirmation || session.Billing.Held != 0 {
		t.Fatal("covered resume required a quote or generated an unnecessary batch", session.Billing)
	}
	billingTestCall(t, h, path+"/billing/cancel", map[string]any{}, token, "", 200)
	for _, q := range session.Questions[:3] {
		billingTestCall(t, h, path+"/answer", map[string]any{"questionId": q.ID, "choice": 0}, token, "", 200)
	}
	if err = store.SetUnlimitedCredits(ctx, user.Email, false); err != nil {
		t.Fatal(err)
	}
	decode(billingTestCall(t, h, path, nil, token, "", 200))
	if session.Billing.UnlimitedCredits {
		t.Fatal("revoked entitlement remained in the saved session")
	}
	billingTestCall(t, h, path+"/refill", map[string]any{"generatedCount": 5, "resume": true, "unlimitedCredits": true}, token, "", 409)
	if calls.Load() != 1 {
		t.Fatal("a client flag bypassed the database entitlement")
	}
	if err = store.SetUnlimitedCredits(ctx, user.Email, true); err != nil {
		t.Fatal(err)
	}
	billingTestCall(t, h, path+"/refill", map[string]any{"generatedCount": 5, "resume": true}, token, "", 502)
	decode(billingTestCall(t, h, path, nil, token, "", 200))
	if len(session.Questions) != 5 || len(session.Attempts) != 3 || !session.Billing.NeedsConfirmation || !session.Billing.UnlimitedCredits {
		t.Fatal("failed generation lost answers or the entitlement", session.Billing)
	}
	decode(billingTestCall(t, h, path+"/refill", map[string]any{"generatedCount": 5, "resume": true}, token, "", 201))
	if len(session.Questions) != 7 || len(session.Attempts) != 3 || session.Billing.Settled != 0 || session.Billing.Held != 0 || session.Billing.NeedsConfirmation || calls.Load() != 4 {
		t.Fatal("retry did not recover the covered training", session.Billing, calls.Load())
	}
	billingTestCall(t, h, path+"/refill", map[string]any{"generatedCount": 5, "resume": true}, token, "", 200)
	if calls.Load() != 4 {
		t.Fatal("duplicate resume generated another batch")
	}
}

func TestGrantCoversFutureBatchesWithoutRewritingSettledCredits(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		billingTestAI(t, w, generationFixtureQuestions(0, 5))
	}))
	defer model.Close()
	cfg := Config{DeepSeekKey: "test-key", DeepSeekBase: model.URL, DeepSeekModel: "grant-active-" + NewID()}
	server := NewServer(cfg, store, &Generator{Content: generationFixtureContent(), Config: cfg, Client: model.Client()})
	user, token, _, err := server.Auth.authenticate(ctx, learnerSession, "register", "grant-active-"+NewID()+"@example.test", "test-password", "训练中授权测试", "")
	if err != nil {
		t.Fatal(err)
	}
	priceID := NewID()
	t.Cleanup(func() {
		_, _ = store.DB.Exec("DELETE FROM billing_prices WHERE id=$1", priceID)
		_, _ = store.DB.Exec("DELETE FROM app_users WHERE id=$1", user.ID)
	})
	owner := "user:" + user.ID
	cleanupBillingOwner(t, store, owner)
	if _, err = store.DB.ExecContext(ctx, `INSERT INTO billing_prices(id,provider,model,batch_prices,currency,note)
		VALUES($1,'deepseek',$2,'[2,4,6,8,10]','CNY','训练中授权测试')`, priceID, cfg.DeepSeekModel); err != nil {
		t.Fatal(err)
	}
	h := server.Handler()
	var session Session
	if err = json.Unmarshal(billingTestCall(t, h, "training", trialInput(7), token, "", 201), &session); err != nil {
		t.Fatal(err)
	}
	if session.Billing.Settled != 10 || session.Billing.Held != 4 || session.Billing.UnlimitedCredits {
		t.Fatal("ordinary session had an unexpected credit allocation", session.Billing)
	}
	if err = store.SetUnlimitedCredits(ctx, user.Email, true); err != nil {
		t.Fatal(err)
	}
	saved, err := store.GetSession(ctx, session.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	quote, err := server.prepareRefillBilling(ctx, Identity{Owner: owner, User: &user}, saved, "")
	if err != nil || !quote.UnlimitedCredits || quote.MaxCredits != 0 || quote.Start != 5 {
		t.Fatal("future batches did not switch to the account entitlement", quote, err)
	}
	saved, err = store.GetSession(ctx, session.ID, owner)
	if err != nil || !saved.Billing.UnlimitedCredits || saved.Billing.Settled != 10 || saved.Billing.Held != 0 || saved.Billing.Released != 4 {
		t.Fatal("grant rewrote settled history or retained the unused priced allocation", saved, err)
	}
	var retained bool
	if err = store.DB.QueryRowContext(ctx, `SELECT NOT q.unlimited_credits AND q.max_credits=14
		FROM billing_quotes q JOIN billing_runs r ON r.id=q.id WHERE r.session_id=$1 AND r.release_reason='entitlement_changed'`, session.ID).Scan(&retained); err != nil || !retained {
		t.Fatal("the old quote snapshot was rewritten", retained, err)
	}
	if err = store.AppendGenerated(ctx, session.ID, owner, 5, []Exercise{
		{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: "The team ___ tomorrow.", Options: []string{"meets", "meet", "meeting", "met"}, Answer: 0, Explanation: "The scheduled meeting uses the simple present."},
		{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: "The teacher ___ in the hall.", Options: []string{"waits", "wait", "waiting", "waited"}, Answer: 0, Explanation: "The singular subject takes a singular verb."},
	}); err != nil {
		t.Fatal(err)
	}
	saved, err = store.GetSession(ctx, session.ID, owner)
	if err != nil || saved.Billing.Settled != 10 || saved.Billing.NeedsConfirmation {
		t.Fatal("covered future batch accrued new credits", saved, err)
	}
}
