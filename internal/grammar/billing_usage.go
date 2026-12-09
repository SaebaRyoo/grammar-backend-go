package grammar

import (
	"context"
	"encoding/json"
	"time"

	"github.com/rs/zerolog/log"
)

type billingScopeKey struct{}
type modelPurposeKey struct{}
type billingScope struct {
	store            *Store
	runID, sessionID string
	start            int
	price            BillingPrice
}

func (s *Server) billingContext(ctx context.Context, quote BillingQuote) (context.Context, error) {
	price, err := scanBillingPrice(s.Store.DB.QueryRowContext(ctx, "SELECT "+billingPriceColumns+" FROM billing_prices WHERE id=$1", quote.PriceID))
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, billingScopeKey{}, billingScope{store: s.Store, runID: quote.ID, sessionID: quote.SessionID, start: quote.Start, price: price}), nil
}

func modelAttemptContext(ctx context.Context, provider, model string) context.Context {
	scope, ok := ctx.Value(billingScopeKey{}).(billingScope)
	if !ok {
		return ctx
	}
	price, err := scope.store.currentBillingPrice(ctx, provider, model)
	if err != nil {
		log.Error().Err(err).Msg("Unable to snapshot supplier rates")
		scope.price = BillingPrice{Currency: scope.price.Currency}
	} else {
		scope.price = price
	}
	return context.WithValue(ctx, billingScopeKey{}, scope)
}

type modelTokenUsage struct {
	Prompt        *int64 `json:"prompt_tokens"`
	Output        *int64 `json:"completion_tokens"`
	CacheHit      *int64 `json:"prompt_cache_hit_tokens"`
	PromptDetails struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func tokenUsageCost(raw json.RawMessage, price BillingPrice, model string) (prompt, cached, output, cost *int64) {
	var usage modelTokenUsage
	if len(raw) == 0 || json.Unmarshal(raw, &usage) != nil || usage.Prompt == nil || usage.Output == nil {
		return
	}
	p, c, o := *usage.Prompt, int64(0), *usage.Output
	if usage.CacheHit != nil {
		c = *usage.CacheHit
	} else if usage.PromptDetails.Cached != nil {
		c = *usage.PromptDetails.Cached
	}
	if p < 0 || o < 0 || c < 0 || c > p || p > 10000000 || o > 10000000 {
		return
	}
	prompt, cached, output = &p, &c, &o
	// Wildcard seed prices intentionally have no supplier cost rates.
	if price.Model != model || price.InputRate == nil || price.CachedRate == nil || price.OutputRate == nil {
		return
	}
	numerator := (p-c)*(*price.InputRate) + c*(*price.CachedRate) + o*(*price.OutputRate)
	total := (numerator + 999999) / 1000000
	cost = &total
	return
}

func recordModelAttempt(ctx context.Context, provider, model string, attempt, status int, outcome, finish string, usage json.RawMessage) string {
	scope, ok := ctx.Value(billingScopeKey{}).(billingScope)
	if !ok {
		return ""
	}
	prompt, cached, output, cost := tokenUsageCost(usage, scope.price, model)
	id := NewID()
	purpose, _ := ctx.Value(modelPurposeKey{}).(string)
	if purpose == "" {
		purpose = "generation"
	}
	var costPriceID *string
	if scope.price.ID != "" {
		costPriceID = &scope.price.ID
	}
	save, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := scope.store.DB.ExecContext(save, `INSERT INTO billing_usage(id,run_id,session_id,start_position,provider,model,attempt,prompt_tokens,cached_tokens,output_tokens,currency,cost_micros,outcome,http_status,finish_reason,cost_price_id,purpose)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17) ON CONFLICT(id) DO NOTHING`,
		id, scope.runID, scope.sessionID, scope.start, provider, model, attempt, prompt, cached, output, scope.price.Currency, cost, outcome, status, finish, costPriceID, purpose)
	if err != nil {
		log.Error().Err(err).Str("attempt_id", id).Msg("Unable to persist AI usage")
		return ""
	}
	return id
}

func rejectModelAttempt(ctx context.Context, id, reason string) {
	scope, ok := ctx.Value(billingScopeKey{}).(billingScope)
	if !ok || id == "" {
		return
	}
	save, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := scope.store.DB.ExecContext(save, "UPDATE billing_usage SET validation_error=$2 WHERE id=$1", id, reason); err != nil {
		log.Error().Err(err).Str("attempt_id", id).Msg("Unable to record AI validation failure")
	}
}
func acceptModelAttempt(ctx context.Context, id string) {
	scope, ok := ctx.Value(billingScopeKey{}).(billingScope)
	if !ok || id == "" {
		return
	}
	save, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := scope.store.DB.ExecContext(save, "UPDATE billing_usage SET outcome='accepted' WHERE id=$1", id); err != nil {
		log.Error().Err(err).Str("attempt_id", id).Msg("Unable to mark accepted AI usage")
	}
}
