package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

var errModelTruncated = generationFailure(502, "AI output was truncated at the token limit. Keep explanations concise.")

type modelEndpoint struct {
	provider, key, base, model string
}

type modelRequest struct {
	purpose, prompt string
	attempt, tokens int
	data            any
}

type modelResponse struct {
	text, usageID string
}

func (g *Generator) endpoint(provider string) (modelEndpoint, error) {
	e := modelEndpoint{provider: provider}
	switch provider {
	case "deepseek":
		e.key, e.base, e.model = g.Config.DeepSeekKey, g.Config.DeepSeekBase, g.Config.DeepSeekModel
		if e.base == "" {
			e.base = "https://api.deepseek.com"
		}
		if e.model == "" {
			e.model = "deepseek-flash"
		}
	case "openai":
		e.key, e.base, e.model = g.Config.OpenAIKey, g.Config.OpenAIBase, g.Config.OpenAIModel
		if e.base == "" {
			e.base = "https://api.openai.com/v1"
		}
		if e.model == "" {
			e.model = "gpt-4.1-mini"
		}
	default:
		return e, generationFailure(400, "Choose a supported AI provider.")
	}
	if e.key == "" {
		return e, generationFailure(503, "The selected AI provider is not configured. Add its API key or choose the question bank.")
	}
	return e, nil
}

func (g *Generator) callModel(ctx context.Context, e modelEndpoint, call modelRequest) (modelResponse, error) {
	slots := g.requests
	if slots == nil {
		slots = exerciseRequests
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return modelResponse{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return modelResponse{}, err
	}
	data, err := json.Marshal(call.data)
	if err != nil {
		return modelResponse{}, err
	}
	body := map[string]any{
		"model": e.model,
		"messages": []map[string]string{
			{"role": "system", "content": call.prompt},
			{"role": "user", "content": string(data)},
		},
		"response_format": map[string]string{"type": "json_object"},
		"max_tokens":      call.tokens,
	}
	if e.provider == "deepseek" {
		body["thinking"] = map[string]string{"type": "disabled"}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return modelResponse{}, err
	}
	accounting := modelAttemptContext(ctx, e.provider, e.model)
	accounting = context.WithValue(accounting, modelPurposeKey{}, call.purpose)
	requestCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, strings.TrimRight(e.base, "/")+"/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return modelResponse{}, generationFailure(503, "The AI provider URL is invalid.")
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 95 * time.Second}
	}
	response, err := client.Do(req)
	if err != nil {
		recordModelAttempt(accounting, e.provider, e.model, call.attempt, 0, "network_error", "", nil)
		log.Warn().Str("provider", e.provider).Str("purpose", call.purpose).Int("attempt", call.attempt).Msg("AI request failed")
		return modelResponse{}, generationFailure(502, "The AI request failed or timed out.")
	}
	defer response.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, 2*1024*1024+1))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		recordModelAttempt(accounting, e.provider, e.model, call.attempt, response.StatusCode, "http_error", "", nil)
		log.Warn().Str("provider", e.provider).Str("purpose", call.purpose).Int("status", response.StatusCode).Msg("AI provider rejected request")
		if response.StatusCode >= 500 {
			return modelResponse{}, &APIError{Status: 502, Code: "AI_PROVIDER_UNAVAILABLE", Message: "模型服务暂时出错，请稍后再试。 / The AI provider is temporarily unavailable."}
		}
		return modelResponse{}, &APIError{Status: 502, Code: "AI_PROVIDER_REJECTED", Message: "The AI provider rejected the request. Check its key, model and quota, or switch provider."}
	}
	if readErr != nil || len(raw) > 2*1024*1024 {
		recordModelAttempt(accounting, e.provider, e.model, call.attempt, response.StatusCode, "invalid", "", nil)
		return modelResponse{}, generationFailure(502, "The model response was incomplete or too large.")
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || len(result.Choices) == 0 {
		recordModelAttempt(accounting, e.provider, e.model, call.attempt, response.StatusCode, "invalid", "", result.Usage)
		return modelResponse{}, generationFailure(502, "The model returned no exercise content.")
	}
	choice := result.Choices[0]
	usageID := recordModelAttempt(accounting, e.provider, e.model, call.attempt, response.StatusCode, "invalid", choice.FinishReason, result.Usage)
	event := log.Info().Str("provider", e.provider).Str("model", e.model).Str("purpose", call.purpose).Int("attempt", call.attempt).Str("finish_reason", choice.FinishReason)
	var usage struct {
		Prompt int `json:"prompt_tokens"`
		Output int `json:"completion_tokens"`
		Total  int `json:"total_tokens"`
	}
	if json.Unmarshal(result.Usage, &usage) == nil {
		event.Int("prompt_tokens", usage.Prompt).Int("completion_tokens", usage.Output).Int("total_tokens", usage.Total)
	}
	event.Msg("AI model response")
	if choice.FinishReason == "length" {
		rejectModelAttempt(ctx, usageID, errModelTruncated.Error())
		return modelResponse{}, errModelTruncated
	}
	text := strings.TrimSpace(choice.Message.Content)
	if strings.HasPrefix(text, "```") {
		text = strings.TrimPrefix(text, "```json")
		text = strings.TrimPrefix(text, "```")
		text = strings.TrimSuffix(strings.TrimSpace(text), "```")
	}
	return modelResponse{text: text, usageID: usageID}, nil
}

func retryableModelError(err error) bool {
	var api *APIError
	return !errors.As(err, &api) || (api.Status == 502 && api.Code != "AI_PROVIDER_REJECTED" && api.Code != "AI_PROVIDER_UNAVAILABLE")
}
