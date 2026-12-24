package grammar

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func routerFixture(t *testing.T) *Server {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "data"), 0755); err != nil {
		t.Fatal(err)
	}
	raw := `{"rules":[{"id":2,"slug":"present-simple","title":"Present Simple"}],"groups":[{"id":1}],"materials":[{"slug":"reading","title":"Reading"}],"hubs":[{"slug":"verbs"}],"documents":[{"slug":"about","title":"About"}]}`
	if err := os.WriteFile(filepath.Join(root, "data/content.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	return &Server{Config: Config{DataRoot: root, AllowedOrigins: []string{"https://grammar.example.test"}}, Auth: &Auth{}}
}

func routerCall(handler http.Handler, method, path, origin, contentType string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, nil)
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	return result
}

func TestGinPublicContentRoutesAndJSONErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := routerFixture(t)
	handler := server.Handler()
	for _, prefix := range []string{"/api", "/api/v1"} {
		for _, path := range []string{"/content", "/rules", "/rules/present-simple", "/materials", "/materials/reading", "/hubs", "/hubs/verbs", "/documents", "/documents/about", "/providers"} {
			result := routerCall(handler, "GET", prefix+path, "", "")
			if result.Code != 200 || !strings.Contains(result.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("%s: %d %s", prefix+path, result.Code, result.Body.String())
			}
		}
		for _, path := range []string{"/rules/missing", "/materials/missing", "/hubs/missing", "/documents/missing", "/not-an-endpoint"} {
			result := routerCall(handler, "GET", prefix+path, "", "")
			if result.Code != 404 || !strings.Contains(result.Body.String(), "error") {
				t.Fatalf("missing %s: %d %s", path, result.Code, result.Body.String())
			}
		}
		method := routerCall(handler, "PUT", prefix+"/auth", "", "")
		if method.Code != 405 || !strings.Contains(method.Body.String(), "error") {
			t.Fatal("unsupported auth method did not use JSON405")
		}
	}
	// The public snapshot is loaded once; requests do not reread changed files.
	if err := os.WriteFile(filepath.Join(server.Config.DataRoot, "data/content.json"), []byte(`{"rules":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	cached := routerCall(handler, "GET", "/api/v1/rules/present-simple", "", "")
	if cached.Code != 200 {
		t.Fatal("content cache unexpectedly reread source file")
	}
}

func TestGinCORSAndGuestCompatibility(t *testing.T) {
	handler := routerFixture(t).Handler()
	preflight := routerCall(handler, "OPTIONS", "/api/v1/training", "https://grammar.example.test", "")
	if preflight.Code != 204 || preflight.Header().Get("Access-Control-Allow-Origin") != "https://grammar.example.test" || !strings.Contains(preflight.Header().Get("Access-Control-Allow-Headers"), "X-Guest-Token") {
		t.Fatal("native/web preflight contract changed")
	}
	denied := routerCall(handler, "GET", "/api/providers", "https://untrusted.example.test", "")
	if denied.Code != 403 {
		t.Fatal("untrusted browser origin accepted")
	}
	unsupported := routerCall(handler, "POST", "/api/training", "https://grammar.example.test", "text/plain")
	if unsupported.Code != 415 {
		t.Fatal("POST body content type not enforced")
	}
	guest := routerCall(handler, "GET", "/api/v1/auth", "", "")
	var body struct {
		GuestToken string `json:"guestToken"`
	}
	if err := json.Unmarshal(guest.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if guest.Code != 200 || !validOpaqueToken(body.GuestToken) {
		t.Fatal("native guest bootstrap no longer works")
	}
}

func TestGinHTTPAdapterAndSafeRecoveryLogs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previous := log.Logger
	var captured bytes.Buffer
	log.Logger = zerolog.New(&captured)
	defer func() { log.Logger = previous }()
	router := gin.New()
	router.Use(ginRequestLogging(), GinRecoveryJSON())
	router.GET("/resource/:id", wrapHTTP(func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, 200, map[string]string{"id": r.PathValue("id")})
	}))
	router.GET("/panic/:id", func(c *gin.Context) { panic("private-panic-value") })
	adapted := routerCall(router, "GET", "/resource/abc", "", "")
	if !strings.Contains(adapted.Body.String(), "abc") {
		t.Fatal("Gin path parameter was not passed to existing HTTP handler")
	}
	request := httptest.NewRequest("GET", "/panic/private-path-value?token=private-query-value", nil)
	request.Header.Set("Authorization", "Bearer private-header-value")
	result := httptest.NewRecorder()
	router.ServeHTTP(result, request)
	if result.Code != 500 || !strings.Contains(result.Body.String(), "error") {
		t.Fatal("panic did not return JSON500")
	}
	for _, secret := range []string{"private-panic-value", "private-path-value", "private-query-value", "private-header-value"} {
		if strings.Contains(captured.String(), secret) {
			t.Fatalf("request/recovery log leaked %s", secret)
		}
	}
	if !strings.Contains(captured.String(), "/panic/:id") {
		t.Fatal("structured request log lacks safe route pattern")
	}
}

func TestPublicBankQuote(t *testing.T) {
	cfg := Config{DataRoot: "../.."}
	generator, err := LoadGenerator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewServer(cfg, nil, generator).Handler()
	req := httptest.NewRequest("POST", "/api/v1/billing/quotes", strings.NewReader(
		`{"ruleIds":[2],"scene":"work","provider":"bank","count":5}`))
	req.Header.Set("Content-Type", "application/json")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, req)
	var quote struct {
		Mode       string
		MaxCredits *int
	}
	if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &quote) != nil || quote.Mode != "free" || quote.MaxCredits == nil || *quote.MaxCredits != 0 {
		t.Fatalf("expected a free bank quote, got %d %s", result.Code, result.Body.String())
	}
}
