package grammar

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rs/zerolog/log"
	"io"
	"net/http"
)

func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func WriteError(w http.ResponseWriter, err error) {
	var api *APIError
	if errors.As(err, &api) {
		v := map[string]string{"error": api.Message}
		if api.Code != "" {
			v["code"] = api.Code
		}
		WriteJSON(w, api.Status, v)
		return
	}
	log.Error().Str("errorType", fmt.Sprintf("%T", err)).Msg("API request failed")
	WriteJSON(w, 503, map[string]string{"error": "The service is temporarily unavailable. Please try again."})
}
func DecodeJSON(w http.ResponseWriter, r *http.Request, target any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(target); err != nil {
		return &APIError{Status: 400, Message: "Enter a valid JSON request (up to 16 KiB)."}
	}
	var tail any
	if err := dec.Decode(&tail); err != io.EOF {
		return &APIError{Status: 400, Message: "Only one JSON object is allowed."}
	}
	return nil
}
