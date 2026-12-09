package grammar

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

func billingPage(r *http.Request) (int, error) {
	value := r.URL.Query().Get("page")
	if value == "" {
		return 1, nil
	}
	page, err := strconv.Atoi(value)
	if err != nil || page < 1 || page > 10000 {
		return 0, &APIError{Status: 400, Message: "页码无效。"}
	}
	return page, nil
}

type billingLedgerItem struct {
	ID           string    `json:"id"`
	SessionID    string    `json:"sessionId"`
	Name         string    `json:"name"`
	Email        string    `json:"email"`
	Kind         string    `json:"kind"`
	Credits      int       `json:"credits"`
	Questions    int       `json:"questions"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	Reason       string    `json:"reason"`
	SessionState string    `json:"sessionState"`
	At           time.Time `json:"at"`
}

func (s *Store) billingLedgerItems(ctx context.Context, owner, search string, page int) ([]billingLedgerItem, bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT l.id,l.session_id,COALESCE(u.name,'访客'),COALESCE(u.email,''),l.kind,l.credits,l.question_count,
		p.provider,q.model,l.reason,l.created_at,
		CASE WHEN s.id IS NULL THEN 'unavailable' WHEN s.expires_at<=now() OR s.purged_at IS NOT NULL THEN 'expired' ELSE 'ready' END
		FROM billing_ledger l JOIN billing_runs r ON r.id=l.run_id JOIN billing_quotes q ON q.id=r.id JOIN billing_prices p ON p.id=q.price_id
		LEFT JOIN training_sessions s ON s.id=l.session_id
		LEFT JOIN app_users u ON u.id=r.user_id WHERE ($1='' OR l.owner_key=$1)
		AND ($2='' OR strpos(lower(COALESCE(u.email,'')||' '||COALESCE(u.name,'')||' '||l.session_id::text),lower($2))>0)
		ORDER BY l.created_at DESC,l.id DESC LIMIT 31 OFFSET $3`, owner, search, (page-1)*30)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	items := []billingLedgerItem{}
	for rows.Next() {
		var item billingLedgerItem
		if err = rows.Scan(&item.ID, &item.SessionID, &item.Name, &item.Email, &item.Kind, &item.Credits, &item.Questions, &item.Provider, &item.Model, &item.Reason, &item.At, &item.SessionState); err != nil {
			return nil, false, err
		}
		items = append(items, item)
	}
	more := len(items) > 30
	if more {
		items = items[:30]
	}
	return items, more, rows.Err()
}
func (s *Server) billingPrices(c *gin.Context) {
	items := []BillingPrice{}
	for _, provider := range []string{"deepseek", "openai"} {
		p, err := s.Store.currentBillingPrice(c.Request.Context(), provider, s.billingModel(provider))
		if err != nil {
			WriteError(c.Writer, err)
			return
		}
		items = append(items, p)
	}
	WriteJSON(c.Writer, 200, gin.H{"mode": "trial", "items": items, "models": gin.H{"deepseek": s.billingModel("deepseek"), "openai": s.billingModel("openai")}})
}
func (s *Server) publishBillingPrice(c *gin.Context) {
	var in struct {
		PreviousID  string `json:"previousId"`
		Provider    string `json:"provider"`
		BatchPrices []int  `json:"batchPrices"`
		Currency    string `json:"currency"`
		InputRate   *int64 `json:"inputRateMicros"`
		CachedRate  *int64 `json:"cachedRateMicros"`
		OutputRate  *int64 `json:"outputRateMicros"`
		Note        string `json:"note"`
	}
	if err := DecodeJSON(c.Writer, c.Request, &in); err != nil {
		WriteError(c.Writer, err)
		return
	}
	valid := validID(in.PreviousID) && (in.Provider == "deepseek" || in.Provider == "openai") && len(in.BatchPrices) == 5 &&
		(in.Currency == "CNY" || in.Currency == "USD") && len(strings.TrimSpace(in.Note)) > 0 && len(in.Note) <= 540
	for _, price := range in.BatchPrices {
		valid = valid && price >= 0 && price <= 1000000
	}
	rates := []*int64{in.InputRate, in.CachedRate, in.OutputRate}
	count := 0
	for _, rate := range rates {
		if rate != nil {
			count++
			valid = valid && *rate >= 0 && *rate <= 10000000000
		}
	}
	if !valid || (count != 0 && count != 3) {
		WriteError(c.Writer, &APIError{Status: 400, Message: "请填写五档整数积分、有效币种和说明；模型费率应全部填写或全部留空。"})
		return
	}
	ctx := c.Request.Context()
	tx, err := s.Store.DB.BeginTx(ctx, nil)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", "billing-price:"+in.Provider); err != nil {
		WriteError(c.Writer, err)
		return
	}
	var previous string
	model := s.billingModel(in.Provider)
	err = tx.QueryRowContext(ctx, "SELECT id FROM billing_prices WHERE provider=$1 AND model IN ($2,'*') ORDER BY created_at DESC,id DESC LIMIT 1", in.Provider, model).Scan(&previous)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	if previous != in.PreviousID {
		WriteError(c.Writer, &APIError{Status: 409, Message: "价目表已被其他管理员更新，请刷新后重试。"})
		return
	}
	id := NewID()
	operator := c.MustGet("operator").(User)
	_, err = tx.ExecContext(ctx, `INSERT INTO billing_prices(id,provider,model,batch_prices,currency,input_rate_micros,cached_rate_micros,output_rate_micros,note,created_by)
		VALUES($1,$2,$3,$4::jsonb,$5,$6,$7,$8,$9,$10)`, id, in.Provider, model, jsonValue(in.BatchPrices), in.Currency, in.InputRate, in.CachedRate, in.OutputRate, strings.TrimSpace(in.Note), operator.ID)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	price, err := scanBillingPrice(s.Store.DB.QueryRowContext(ctx, "SELECT "+billingPriceColumns+" FROM billing_prices WHERE id=$1", id))
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	WriteJSON(c.Writer, 201, price)
}
func (s *Server) adminBillingLedger(c *gin.Context) {
	page, err := billingPage(c.Request)
	search := strings.TrimSpace(c.Query("q"))
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	if len(search) > 180 {
		WriteError(c.Writer, &APIError{Status: 400, Message: "搜索内容过长。"})
		return
	}
	items, more, err := s.Store.billingLedgerItems(c.Request.Context(), "", search, page)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	WriteJSON(c.Writer, 200, gin.H{"mode": "trial", "items": items, "hasMore": more, "page": page})
}

type billingUsageItem struct {
	ID              string    `json:"id"`
	SessionID       string    `json:"sessionId"`
	Provider        string    `json:"provider"`
	Model           string    `json:"model"`
	Attempt         int       `json:"attempt"`
	Purpose         string    `json:"purpose"`
	ValidationError string    `json:"validationError"`
	Start           int       `json:"start"`
	Prompt          *int64    `json:"promptTokens"`
	Cached          *int64    `json:"cachedTokens"`
	Output          *int64    `json:"outputTokens"`
	Currency        string    `json:"currency"`
	Cost            *int64    `json:"costMicros"`
	CostPriceID     *string   `json:"costPriceId"`
	Outcome         string    `json:"outcome"`
	Delivered       bool      `json:"delivered"`
	At              time.Time `json:"at"`
}

func (s *Server) adminBillingUsage(c *gin.Context) {
	page, err := billingPage(c.Request)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	provider := c.Query("provider")
	days, err := billingDays(c.Request)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	if provider != "" && provider != "deepseek" && provider != "openai" {
		WriteError(c.Writer, &APIError{Status: 400, Message: "模型筛选无效。"})
		return
	}
	rows, err := s.Store.DB.QueryContext(c.Request.Context(), `SELECT id,session_id,provider,model,attempt,start_position,prompt_tokens,cached_tokens,output_tokens,currency,cost_micros,outcome,delivered,created_at,cost_price_id,purpose,validation_error
		FROM billing_usage WHERE ($1='' OR provider=$1) AND created_at>=now()-$3*interval '1 day' ORDER BY created_at DESC,id DESC LIMIT 31 OFFSET $2`, provider, (page-1)*30, days)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	defer rows.Close()
	items := []billingUsageItem{}
	for rows.Next() {
		var item billingUsageItem
		if err = rows.Scan(&item.ID, &item.SessionID, &item.Provider, &item.Model, &item.Attempt, &item.Start, &item.Prompt, &item.Cached, &item.Output, &item.Currency, &item.Cost, &item.Outcome, &item.Delivered, &item.At, &item.CostPriceID, &item.Purpose, &item.ValidationError); err != nil {
			WriteError(c.Writer, err)
			return
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		WriteError(c.Writer, err)
		return
	}
	more := len(items) > 30
	if more {
		items = items[:30]
	}
	WriteJSON(c.Writer, 200, gin.H{"items": items, "hasMore": more, "page": page})
}
func billingDays(r *http.Request) (int, error) {
	value := r.URL.Query().Get("days")
	if value == "" {
		return 30, nil
	}
	days, err := strconv.Atoi(value)
	if err != nil || (days != 7 && days != 14 && days != 30) {
		return 0, &APIError{Status: 400, Message: "统计时段无效。"}
	}
	return days, nil
}
func (s *Server) billingOverview(c *gin.Context) {
	days, err := billingDays(c.Request)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	ctx := c.Request.Context()
	if err := s.Store.expireBillingRuns(ctx, ""); err != nil {
		WriteError(c.Writer, err)
		return
	}
	var credits, questions, batches, held int64
	err = s.Store.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(credits),0),COALESCE(SUM(question_count),0),COUNT(*)
		FROM billing_ledger WHERE kind='consume' AND created_at>=now()-$1*interval '1 day'`, days).Scan(&credits, &questions, &batches)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	if err = s.Store.DB.QueryRowContext(ctx, "SELECT COALESCE(SUM(remaining_credits),0) FROM billing_runs WHERE status='active'").Scan(&held); err != nil {
		WriteError(c.Writer, err)
		return
	}
	type costGroup struct {
		Provider  string `json:"provider"`
		Model     string `json:"model"`
		Currency  string `json:"currency"`
		Attempts  int64  `json:"attempts"`
		Delivered int64  `json:"delivered"`
		Failed    int64  `json:"failed"`
		Unpriced  int64  `json:"unpriced"`
		Cost      int64  `json:"costMicros"`
		Prompt    int64  `json:"promptTokens"`
		Cached    int64  `json:"cachedTokens"`
		Output    int64  `json:"outputTokens"`
	}
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT provider,model,currency,COUNT(*),COUNT(*) FILTER(WHERE delivered),
		COUNT(*) FILTER(WHERE outcome<>'accepted'),COUNT(*) FILTER(WHERE cost_micros IS NULL),COALESCE(SUM(cost_micros),0),
		COALESCE(SUM(prompt_tokens),0),COALESCE(SUM(cached_tokens),0),COALESCE(SUM(output_tokens),0)
		FROM billing_usage WHERE created_at>=now()-$1*interval '1 day' GROUP BY provider,model,currency ORDER BY provider,model,currency`, days)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	costs := []costGroup{}
	for rows.Next() {
		var item costGroup
		if err = rows.Scan(&item.Provider, &item.Model, &item.Currency, &item.Attempts, &item.Delivered, &item.Failed, &item.Unpriced, &item.Cost, &item.Prompt, &item.Cached, &item.Output); err != nil {
			rows.Close()
			WriteError(c.Writer, err)
			return
		}
		costs = append(costs, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	type trialDay struct {
		Day       string `json:"day"`
		Credits   int64  `json:"credits"`
		Questions int64  `json:"questions"`
	}
	daily := []trialDay{}
	rows, err = s.Store.DB.QueryContext(ctx, `SELECT to_char(created_at AT TIME ZONE 'Asia/Shanghai','YYYY-MM-DD'),SUM(credits),SUM(question_count)
		FROM billing_ledger WHERE kind='consume' AND created_at>=now()-$1*interval '1 day' GROUP BY 1 ORDER BY 1`, days)
	if err != nil {
		WriteError(c.Writer, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var item trialDay
		if err = rows.Scan(&item.Day, &item.Credits, &item.Questions); err != nil {
			WriteError(c.Writer, err)
			return
		}
		daily = append(daily, item)
	}
	if err = rows.Err(); err != nil {
		WriteError(c.Writer, err)
		return
	}
	WriteJSON(c.Writer, 200, gin.H{"mode": "trial", "days": days, "credits": credits, "questions": questions, "batches": batches, "heldCredits": held, "costs": costs, "daily": daily})
}
