package grammar

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestUnlimitedCreditsAreAccountScopedAndQuotesKeepTheirSnapshot(t *testing.T) {
	store, _ := integrationStore(t)
	ctx := context.Background()
	model := "unlimited-" + NewID()
	server := NewServer(Config{DeepSeekModel: model}, store, &Generator{Content: generationFixtureContent()})
	h := server.Handler()
	user, token, _, err := server.Auth.authenticate(ctx, learnerSession, "register", "unlimited-"+NewID()+"@example.test", "test-password", "积分权益测试", "")
	if err != nil {
		t.Fatal(err)
	}
	other, otherToken, _, err := server.Auth.authenticate(ctx, learnerSession, "register", "ordinary-"+NewID()+"@example.test", "test-password", "普通账户测试", "")
	if err != nil {
		t.Fatal(err)
	}
	priceID := NewID()
	t.Cleanup(func() {
		_, _ = store.DB.Exec("DELETE FROM billing_prices WHERE id=$1", priceID)
		_, _ = store.DB.Exec("DELETE FROM app_users WHERE id IN ($1,$2)", user.ID, other.ID)
	})
	owner, otherOwner := "user:"+user.ID, "user:"+other.ID
	cleanupBillingOwner(t, store, owner, otherOwner)
	if _, err = store.DB.ExecContext(ctx, `INSERT INTO billing_prices(id,provider,model,batch_prices,currency,input_rate_micros,cached_rate_micros,output_rate_micros,note)
		VALUES($1,'deepseek',$2,'[2,4,6,8,10]','CNY',2000000,200000,8000000,'权益回归测试')`, priceID, model); err != nil {
		t.Fatal(err)
	}
	identity := Identity{Owner: owner, User: &user}
	input := trialInput(7)
	original, err := server.newBillingQuote(ctx, identity, input, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if original.UnlimitedCredits || original.MaxCredits != 14 {
		t.Fatal("ordinary accounts must receive the configured estimate", original)
	}
	if err = store.SetAdminAccess(ctx, other.Email, true); err != nil {
		t.Fatal(err)
	}
	if err = store.SetUnlimitedCredits(ctx, " "+strings.ToUpper(user.Email)+" ", true); err != nil {
		t.Fatal(err)
	}
	if err = store.SetUnlimitedCredits(ctx, user.Email, true); err != nil {
		t.Fatal(err)
	}
	assertAccount := func(auth string, unlimited bool) {
		t.Helper()
		var account struct {
			UnlimitedCredits bool `json:"unlimitedCredits"`
		}
		if err := json.Unmarshal(billingTestCall(t, h, "billing/account", nil, auth, "", 200), &account); err != nil {
			t.Fatal(err)
		}
		if account.UnlimitedCredits != unlimited {
			t.Fatal("account entitlement does not match the authenticated learner", account.UnlimitedCredits)
		}
	}
	assertAccount(token, true)
	assertAccount(otherToken, false)
	assertAccount("", false)
	var forged BillingQuote
	if err = json.Unmarshal(billingTestCall(t, h, "billing/quotes", map[string]any{
		"ruleIds": []int{2}, "sectionIds": []string{"2-1"}, "scene": "life", "provider": "deepseek", "count": 7, "unlimitedCredits": true,
	}, otherToken, "", 201), &forged); err != nil {
		t.Fatal(err)
	}
	if forged.UnlimitedCredits || forged.MaxCredits != 14 {
		t.Fatal("a client forged unlimited credits", forged)
	}
	var admin bool
	if err = store.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM admin_members WHERE user_id=$1)", user.ID).Scan(&admin); err != nil || admin {
		t.Fatal("unlimited credits changed dashboard access", err)
	}
	otherQuote, err := server.newBillingQuote(ctx, Identity{Owner: otherOwner, User: &other}, input, "", 0)
	if err != nil || otherQuote.UnlimitedCredits || otherQuote.MaxCredits != 14 {
		t.Fatal("dashboard access or another account's entitlement leaked into the quote", otherQuote, err)
	}
	unlimited, err := server.newBillingQuote(ctx, identity, input, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !unlimited.UnlimitedCredits || unlimited.MaxCredits != 0 || len(unlimited.BatchPrices) != 5 {
		t.Fatal("unlimited account did not receive covered credits", unlimited)
	}
	for _, credits := range unlimited.BatchPrices {
		if credits != 0 {
			t.Fatal("unlimited quote advertises a credit obligation", unlimited.BatchPrices)
		}
	}
	// A pre-existing ordinary quote keeps its positive locked price after a grant.
	locked, err := store.startBillingRun(ctx, original.ID, owner, input, "", 0)
	if err != nil || locked.UnlimitedCredits || locked.MaxCredits != 14 || locked.BatchPrices[4] != 10 {
		t.Fatal("grant retroactively changed an existing quote", locked, err)
	}
	makeQuestions := func(count int) []Exercise {
		questions := make([]Exercise, count)
		for index := range questions {
			questions[index] = Exercise{ID: NewID(), RuleID: 2, SectionID: "2-1", Sentence: "The team ___ here.", Options: []string{"works", "work", "working", "worked"}, Answer: 0, Explanation: "Use the subject's matching verb form."}
		}
		return questions
	}
	ordinarySession := &Session{ID: original.SessionID, Owner: owner, RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "life", Provider: "deepseek", Questions: makeQuestions(5), QuestionCount: 7}
	if err = store.SaveSession(ctx, ordinarySession); err != nil {
		t.Fatal(err)
	}
	ordinarySaved, err := store.GetSession(ctx, ordinarySession.ID, owner)
	if err != nil || ordinarySaved.Billing.Settled != 10 || ordinarySaved.Billing.Held != 4 {
		t.Fatal("existing ordinary quote did not settle at its locked price", ordinarySaved, err)
	}
	if err = store.SetUnlimitedCredits(ctx, user.Email, false); err != nil {
		t.Fatal(err)
	}
	assertAccount(token, false)
	// Revocation affects future quotes. A quote already offered as covered stays covered.
	locked, err = store.startBillingRun(ctx, unlimited.ID, owner, input, "", 0)
	if err != nil || !locked.UnlimitedCredits || locked.MaxCredits != 0 || locked.BatchPrices[4] != 0 {
		t.Fatal("revocation rewrote a covered quote", locked, err)
	}
	accounting, err := server.billingContext(ctx, locked)
	if err != nil {
		t.Fatal(err)
	}
	accounting = modelAttemptContext(accounting, "deepseek", model)
	usageID := recordModelAttempt(accounting, "deepseek", model, 1, 200, "invalid", "stop", json.RawMessage(`{"prompt_tokens":1000,"prompt_cache_hit_tokens":200,"completion_tokens":100}`))
	if usageID == "" {
		t.Fatal("unlimited generation did not record supplier usage")
	}
	acceptModelAttempt(accounting, usageID)
	freeSession := &Session{ID: unlimited.SessionID, Owner: owner, RuleIDs: []int{2}, SectionIDs: []string{"2-1"}, Scene: "life", Provider: "deepseek", Questions: makeQuestions(5), QuestionCount: 7}
	if err = store.SaveSession(ctx, freeSession); err != nil {
		t.Fatal(err)
	}
	if err = store.AppendGenerated(ctx, freeSession.ID, owner, 5, makeQuestions(2)); err != nil {
		t.Fatal(err)
	}
	freeSaved, err := store.GetSession(ctx, freeSession.ID, owner)
	if err != nil || freeSaved.Billing.Settled != 0 || freeSaved.Billing.Held != 0 || freeSaved.Billing.NeedsConfirmation {
		t.Fatal("covered batches accrued a credit obligation", freeSaved, err)
	}
	var credits, batches int
	if err = store.DB.QueryRowContext(ctx, "SELECT COALESCE(SUM(credits),0),COUNT(*) FROM billing_ledger WHERE session_id=$1 AND kind='consume'", freeSession.ID).Scan(&credits, &batches); err != nil || credits != 0 || batches != 2 {
		t.Fatal("covered batches were not recorded at zero credits", credits, batches, err)
	}
	var cost, prompt int
	var delivered bool
	if err = store.DB.QueryRowContext(ctx, "SELECT cost_micros,prompt_tokens,delivered FROM billing_usage WHERE id=$1", usageID).Scan(&cost, &prompt, &delivered); err != nil || cost != 2440 || prompt != 1000 || !delivered {
		t.Fatal("supplier cost was suppressed by unlimited credits", cost, prompt, delivered, err)
	}
	afterRevocation, err := server.newBillingQuote(ctx, identity, input, "", 0)
	if err != nil || afterRevocation.UnlimitedCredits || afterRevocation.MaxCredits != 14 {
		t.Fatal("future quotes ignored revocation", afterRevocation, err)
	}
	if err = store.SetUnlimitedCredits(ctx, "missing-"+NewID()+"@example.test", true); err == nil {
		t.Fatal("a missing account was silently created or granted")
	}
}
