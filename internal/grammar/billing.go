package grammar

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// The first release records a trial ledger. Credits are estimates, with no
// currency conversion, payment collection or deduction from a real wallet.
type BillingPrice struct {
	ID          string    `json:"id"`
	Provider    string    `json:"provider"`
	Model       string    `json:"model"`
	BatchPrices []int     `json:"batchPrices"`
	Currency    string    `json:"currency"`
	InputRate   *int64    `json:"inputRateMicros"`
	CachedRate  *int64    `json:"cachedRateMicros"`
	OutputRate  *int64    `json:"outputRateMicros"`
	Note        string    `json:"note"`
	CreatedAt   time.Time `json:"createdAt"`
}
type BillingQuote struct {
	ID               string    `json:"id"`
	Mode             string    `json:"mode"`
	SessionID        string    `json:"sessionId"`
	Provider         string    `json:"provider"`
	Model            string    `json:"model"`
	Start            int       `json:"start"`
	QuestionCount    int       `json:"questionCount"`
	MaxCredits       int       `json:"maxCredits"`
	BatchPrices      []int     `json:"batchPrices"`
	PriceID          string    `json:"priceId"`
	Note             string    `json:"note"`
	ExpiresAt        time.Time `json:"expiresAt"`
	UnlimitedCredits bool      `json:"unlimitedCredits"`
}
type TrainingBilling struct {
	Mode              string `json:"mode"`
	Settled           int    `json:"settledCredits"`
	Held              int    `json:"heldCredits"`
	Released          int    `json:"releasedCredits"`
	NeedsConfirmation bool   `json:"needsConfirmation"`
	UnlimitedCredits  bool   `json:"unlimitedCredits"`
}

func (s *Server) billingModel(provider string) string {
	if provider == "openai" {
		if s.Config.OpenAIModel != "" {
			return s.Config.OpenAIModel
		}
		return "gpt-4.1-mini"
	}
	if s.Config.DeepSeekModel != "" {
		return s.Config.DeepSeekModel
	}
	return "deepseek-flash"
}

const billingPriceColumns = "id,provider,model,batch_prices,currency,input_rate_micros,cached_rate_micros,output_rate_micros,note,created_at"

func scanBillingPrice(row rowScanner) (BillingPrice, error) {
	var p BillingPrice
	var prices []byte
	err := row.Scan(&p.ID, &p.Provider, &p.Model, &prices, &p.Currency, &p.InputRate, &p.CachedRate, &p.OutputRate, &p.Note, &p.CreatedAt)
	if err == nil {
		err = json.Unmarshal(prices, &p.BatchPrices)
	}
	return p, err
}
func (s *Store) currentBillingPrice(ctx context.Context, provider, model string) (BillingPrice, error) {
	return scanBillingPrice(s.DB.QueryRowContext(ctx, "SELECT "+billingPriceColumns+" FROM billing_prices WHERE provider=$1 AND model IN ($2,'*') ORDER BY created_at DESC,id DESC LIMIT 1", provider, model))
}
func trialCredits(prices []int, count int) int {
	total := 0
	for count > 0 {
		batch := min(5, count)
		total += prices[batch-1]
		count -= batch
	}
	return total
}
func billingInputHash(input TrainingInput) string {
	// Allocation and vocabulary are server-owned and omitted by JSON encoding.
	input.TimeZone = ""
	raw, _ := json.Marshal(input)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func (s *Server) newBillingQuote(ctx context.Context, identity Identity, input TrainingInput, sessionID string, start int) (BillingQuote, error) {
	price, err := s.Store.currentBillingPrice(ctx, input.Provider, s.billingModel(input.Provider))
	if err != nil {
		return BillingQuote{}, err
	}
	if sessionID == "" {
		sessionID = NewID()
	}
	quote := BillingQuote{ID: NewID(), Mode: "trial", SessionID: sessionID, Provider: input.Provider, Model: s.billingModel(input.Provider), Start: start, QuestionCount: input.Count - start, MaxCredits: trialCredits(price.BatchPrices, input.Count-start), BatchPrices: price.BatchPrices, PriceID: price.ID, Note: price.Note}
	quote.UnlimitedCredits, err = s.Store.hasUnlimitedCredits(ctx, identity)
	if err != nil {
		return BillingQuote{}, err
	}
	if quote.UnlimitedCredits {
		quote.MaxCredits = 0
		quote.BatchPrices = make([]int, len(price.BatchPrices))
	}
	var userID *string
	if identity.User != nil {
		userID = &identity.User.ID
	}
	err = s.Store.DB.QueryRowContext(ctx, `INSERT INTO billing_quotes(id,owner_key,user_id,session_id,input_hash,price_id,start_position,target_count,max_credits,model,unlimited_credits)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING expires_at`,
		quote.ID, identity.Owner, userID, sessionID, billingInputHash(input), price.ID, start, input.Count, quote.MaxCredits, quote.Model, quote.UnlimitedCredits).Scan(&quote.ExpiresAt)
	return quote, err
}

func (s *Store) startBillingRun(ctx context.Context, id, owner string, input TrainingInput, sessionID string, start int) (BillingQuote, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return BillingQuote{}, err
	}
	defer tx.Rollback()
	q, err := startBillingRunTx(ctx, tx, id, owner, input, sessionID, start)
	if err != nil {
		return q, err
	}
	return q, tx.Commit()
}

// Reserve credits and insert the initial job in the same short transaction.
func startBillingRunTx(ctx context.Context, tx *sql.Tx, id, owner string, input TrainingInput, sessionID string, start int) (BillingQuote, error) {
	var err error
	q := BillingQuote{ID: id, Mode: "trial"}
	var hash string
	var target int
	var userID *string
	err = tx.QueryRowContext(ctx, `SELECT q.session_id,q.input_hash,q.start_position,q.target_count,q.max_credits,q.price_id,q.expires_at,q.user_id,p.provider,q.model,p.batch_prices,p.note,q.unlimited_credits
		FROM billing_quotes q JOIN billing_prices p ON p.id=q.price_id WHERE q.id=$1 AND q.owner_key=$2 FOR UPDATE OF q`, id, owner).
		Scan(&q.SessionID, &hash, &q.Start, &target, &q.MaxCredits, &q.PriceID, &q.ExpiresAt, &userID, &q.Provider, &q.Model, newJSONScan(&q.BatchPrices), &q.Note, &q.UnlimitedCredits)
	if errors.Is(err, sql.ErrNoRows) {
		return q, &APIError{Status: 404, Message: "试算报价不存在。"}
	}
	if err != nil {
		return q, err
	}
	if q.UnlimitedCredits {
		q.BatchPrices = make([]int, len(q.BatchPrices))
	}
	q.QuestionCount = target - q.Start
	if hash != billingInputHash(input) || target != input.Count || q.Start != start || (sessionID != "" && q.SessionID != sessionID) {
		return q, &APIError{Status: 409, Code: "QUOTE_CHANGED", Message: "训练配置已变化，请重新获取积分试算。"}
	}
	var status string
	err = tx.QueryRowContext(ctx, "SELECT status FROM billing_runs WHERE id=$1", id).Scan(&status)
	if err == nil {
		if status == "released" {
			var delivered bool
			if q.Start == 0 {
				if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM training_sessions WHERE id=$1)", q.SessionID).Scan(&delivered); err != nil {
					return q, err
				}
			}
			if !delivered {
				return q, &APIError{Status: 409, Code: "QUOTE_RELEASED", Message: "该次试算已释放，请重新确认后继续。"}
			}
		}
		return q, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return q, err
	}
	if !q.ExpiresAt.After(time.Now()) {
		return q, &APIError{Status: 409, Code: "QUOTE_EXPIRED", Message: "积分试算已过期，请重新获取。"}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO billing_runs(id,session_id,owner_key,user_id,target_count,delivered_position,remaining_credits,status)
		VALUES($1,$2,$3,$4,$5,$6,$7,'active')`, id, q.SessionID, owner, userID, target, start, q.MaxCredits)
	if err != nil {
		return q, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO billing_ledger(id,run_id,session_id,owner_key,kind,credits) VALUES($1,$2,$3,$4,'reserve',$5)`, NewID(), id, q.SessionID, owner, q.MaxCredits)
	if err != nil {
		return q, err
	}
	return q, nil
}

// JSON scanning is shared by the quote, ledger and reporting queries.
type jsonScan struct{ target any }

func newJSONScan(target any) *jsonScan { return &jsonScan{target: target} }
func (j *jsonScan) Scan(value any) error {
	if value == nil {
		return nil
	}
	switch v := value.(type) {
	case []byte:
		return json.Unmarshal(v, j.target)
	case string:
		return json.Unmarshal([]byte(v), j.target)
	default:
		return errors.New("invalid JSON database value")
	}
}

// The price of every block (including the final short block) is fixed by
// the original quote. Split it proportionally across partial deliveries,
// rounding only the cumulative total, so splitting never adds a credit.
func deliveredCredits(prices []int, quoted, delivered int) int {
	credits := 0
	for delivered > 0 && quoted > 0 {
		size := min(5, quoted)
		n := min(size, delivered)
		credits += prices[size-1] * n / size
		delivered -= n
		quoted -= n
	}
	return credits
}

func settleBillingBatch(ctx context.Context, tx ormConnection, sessionID string, start, count int) error {
	var id, owner string
	var position, target, remaining, quoteStart int
	var prices []int
	var unlimited bool
	err := tx.QueryRowContext(ctx, `SELECT r.id,r.owner_key,r.delivered_position,r.target_count,r.remaining_credits,p.batch_prices,q.unlimited_credits,q.start_position
		FROM billing_runs r JOIN billing_quotes q ON q.id=r.id JOIN billing_prices p ON p.id=q.price_id
		WHERE r.session_id=$1 AND r.status='active' FOR UPDATE OF r`, sessionID).
		Scan(&id, &owner, &position, &target, &remaining, newJSONScan(&prices), &unlimited, &quoteStart)
	if errors.Is(err, sql.ErrNoRows) {
		var billed bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM billing_runs WHERE session_id=$1)", sessionID).Scan(&billed); err != nil {
			return err
		}
		if billed {
			return &APIError{Status: 409, Code: "BILLING_CONFIRMATION_REQUIRED", Message: "请重新确认后续题目的积分试算。"}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if start != position || start < quoteStart || count > min(5, target-position) || count <= 0 {
		return &APIError{Status: 409, Message: "本批题目与试算交付位置不一致。"}
	}
	quoted, before := target-quoteStart, start-quoteStart
	cost := deliveredCredits(prices, quoted, before+count) - deliveredCredits(prices, quoted, before)
	if unlimited {
		cost = 0
	}
	if cost > remaining {
		return &APIError{Status: 409, Message: "本批试算额度不足，请重新确认。"}
	}
	var valid bool
	if err = tx.QueryRowContext(ctx, "SELECT expires_at>now() FROM billing_runs WHERE id=$1", id).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return &APIError{Status: 409, Code: "BILLING_CONFIRMATION_REQUIRED", Message: "后续题目的试算已过期，请重新确认。"}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO billing_ledger(id,run_id,session_id,owner_key,kind,credits,start_position,question_count)
		VALUES($1,$2,$3,$4,'consume',$5,$6,$7)`, NewID(), id, sessionID, owner, cost, start, count)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE billing_runs SET delivered_position=$2,settled_credits=settled_credits+$3,remaining_credits=remaining_credits-$3,
		status=CASE WHEN $2>=target_count THEN 'completed' ELSE 'active' END WHERE id=$1`, id, start+count, cost)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE billing_usage SET delivered=true
		WHERE run_id=$1 AND start_position=$2 AND outcome='accepted'`, id, start)
	return err
}

func (s *Store) releaseBillingRun(ctx context.Context, id, reason string) error {
	return releaseBillingRun(ctx, s.DB, id, reason)
}
func releaseBillingRun(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, id, reason string) error {
	_, err := db.ExecContext(ctx, `WITH released AS (
		UPDATE billing_runs SET status='released',release_reason=$2,released_credits=released_credits+remaining_credits,remaining_credits=0
		WHERE id=$1 AND status='active' RETURNING id,session_id,owner_key,released_credits)
		INSERT INTO billing_ledger(id,run_id,session_id,owner_key,kind,credits,reason)
		SELECT $3,id,session_id,owner_key,'release',released_credits,$2 FROM released`, id, reason, NewID())
	return err
}
func (s *Store) expireBillingRuns(ctx context.Context, owner string) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT r.id FROM billing_runs r WHERE r.status='active' AND ($1='' OR r.owner_key=$1)
		AND (r.expires_at<=now() OR EXISTS(SELECT 1 FROM training_sessions s WHERE s.id=r.session_id AND (s.expires_at<=now() OR s.purged_at IS NOT NULL)))`, owner)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err = s.releaseBillingRun(ctx, id, "expired"); err != nil {
			return err
		}
	}
	return nil
}
func trainingBilling(ctx context.Context, tx ormConnection, id string) (*TrainingBilling, error) {
	v := &TrainingBilling{Mode: "trial"}
	var count int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(settled_credits),0),COALESCE(SUM(remaining_credits) FILTER(WHERE status='active' AND expires_at>now()),0),
		COALESCE(SUM(released_credits),0),COALESCE(MAX(delivered_position)<MAX(target_count) AND NOT BOOL_OR(status='active' AND expires_at>now()),false)
		FROM billing_runs WHERE session_id=$1`, id).Scan(&count, &v.Settled, &v.Held, &v.Released, &v.NeedsConfirmation)
	if err != nil || count == 0 {
		return nil, err
	}
	// The current learner entitlement is independent of historical quote prices.
	// Reading it here lets an existing training reflect a grant or revocation.
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(u.unlimited_credits,false)
		FROM training_sessions s LEFT JOIN app_users u ON s.owner_key='user:'||u.id::text WHERE s.id=$1`, id).Scan(&v.UnlimitedCredits)
	if err != nil {
		return nil, err
	}
	return v, nil
}
