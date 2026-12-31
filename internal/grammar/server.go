package grammar

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Server struct {
	queue          aiQueue
	history        vocabularyHistory
	Config         Config
	Store          *Store
	Auth           *Auth
	Generator      *Generator
	Content        *Content
	contentOnce    sync.Once
	contentData    map[string]json.RawMessage
	contentAliases map[string]string
	contentErr     error
}

func LoadGenerator(config Config) (*Generator, error) {
	raw, err := os.ReadFile(filepath.Join(config.DataRoot, "data/content.json"))
	if err != nil {
		return nil, err
	}
	var content Content
	if err = json.Unmarshal(raw, &content); err != nil {
		return nil, err
	}
	bankRaw, err := os.ReadFile(filepath.Join(config.DataRoot, "data/question-bank.json"))
	if err != nil {
		return nil, err
	}
	g := &Generator{Content: &content, Config: config, Client: &http.Client{Timeout: 95 * time.Second}}
	g.Vocabulary, err = loadVocabulary(config.DataRoot)
	if err != nil {
		return nil, err
	}
	g.glossary, err = loadSentenceGlossary(config.DataRoot, g.Vocabulary)
	if err != nil {
		return nil, err
	}
	g.WordSources, err = loadWordSources(config.DataRoot)
	if err != nil {
		return nil, err
	}
	g.Bank, err = loadBank(bankRaw, g.Vocabulary)
	if err != nil {
		return nil, err
	}
	return g, nil
}
func NewServer(config Config, store *Store, generator *Generator) *Server {
	if config.AIConcurrency <= 0 {
		config.AIConcurrency = defaultAIConcurrency
	}
	if config.AIQueueCapacity <= 0 {
		config.AIQueueCapacity = defaultAIQueueCapacity
	}
	configured := *generator
	configured.requests = make(chan struct{}, config.AIConcurrency)
	s := &Server{Config: config, Store: store, Auth: &Auth{Store: store, SecureCookies: config.SecureCookies}, Generator: &configured, Content: generator.Content}
	s.queue.ctx, s.queue.cancel = context.WithCancel(context.Background())
	s.queue.admit = make(chan struct{}, 1)
	return s
}

// GinRecoveryJSON avoids dumping request headers, bodies or panic values into logs.
func GinRecoveryJSON() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error().Str("panicType", fmt.Sprintf("%T", recovered)).Msg("HTTP handler panic")
				if !c.Writer.Written() {
					WriteError(c.Writer, &APIError{Status: 500, Message: "The service is temporarily unavailable. Please try again."})
				}
				c.Abort()
			}
		}()
		c.Next()
	}
}

func ginRequestLogging() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		status := c.Writer.Status()
		event := log.Info()
		if status >= 500 {
			event = log.Error()
		} else if status >= 400 {
			event = log.Warn()
		}
		// Route patterns are safe to log; raw URLs/query strings may contain secrets.
		event.Str("method", c.Request.Method).Str("route", route).Int("status", status).Dur("duration", time.Since(start)).Msg("HTTP request")
	}
}

func wrapHTTP(handler http.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		for _, parameter := range c.Params {
			c.Request.SetPathValue(parameter.Key, parameter.Value)
		}
		handler(c.Writer, c.Request)
	}
}

func (s *Server) Handler() http.Handler {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.HandleMethodNotAllowed = true
	router.RedirectTrailingSlash = false
	router.RedirectFixedPath = false
	_ = router.SetTrustedProxies(nil)
	router.Use(ginRequestLogging(), GinRecoveryJSON(), s.cors())
	router.StaticFS("/content", gin.Dir(filepath.Join(s.Config.DataRoot, "public", "content"), false))
	s.mountOperations(router)
	router.NoRoute(func(c *gin.Context) { WriteError(c.Writer, &APIError{Status: 404, Message: "Endpoint not found."}) })
	router.NoMethod(func(c *gin.Context) { WriteError(c.Writer, &APIError{Status: 405, Message: "Method not allowed."}) })
	router.GET("/healthz", wrapHTTP(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.Store.DB.PingContext(ctx); err != nil {
			WriteError(w, err)
			return
		}
		WriteJSON(w, 200, map[string]string{"status": "ok"})
	}))
	for _, prefix := range []string{"/api", "/api/v1"} {
		api := router.Group(prefix)
		s.mountBilling(api)
		api.GET("/ai/jobs/:id", wrapHTTP(s.getAIJob))
		api.GET("/auth", gin.WrapH(s.Auth))
		api.POST("/auth", gin.WrapH(s.Auth))
		api.GET("/scenes", func(c *gin.Context) {
			WriteJSON(c.Writer, 200, gin.H{"scenes": vocabularyScenes})
		})
		api.GET("/providers", wrapHTTP(func(w http.ResponseWriter, r *http.Request) {
			WriteJSON(w, 200, map[string]any{"deepseek": s.Config.DeepSeekKey != "", "openai": s.Config.OpenAIKey != "", "storage": "postgresql", "bank": true})
		}))
		api.POST("/training", wrapHTTP(s.createTraining))
		api.POST("/textbook/review", wrapHTTP(s.checkTextbook))
		api.GET("/vocabulary", wrapHTTP(s.vocabularyIndex))
		api.POST("/vocabulary", wrapHTTP(s.createVocabulary))
		api.GET("/vocabulary/:id", wrapHTTP(s.vocabularySession))
		api.POST("/vocabulary/:id/:action", wrapHTTP(s.vocabularySession))
		api.POST("/expression", wrapHTTP(s.createExpression))
		api.GET("/expression/:id", wrapHTTP(s.getExpression))
		api.POST("/expression/:id/feedback", wrapHTTP(s.reviewExpression))
		api.GET("/training/:id", wrapHTTP(s.getTraining))
		api.POST("/training/:id/answer", wrapHTTP(s.answer))
		api.POST("/training/:id/refill", wrapHTTP(s.refillTraining))
		api.GET("/progress", wrapHTTP(s.progress))
		api.GET("/study/streak", wrapHTTP(s.getStudyStreak))
		api.POST("/lesson-checks/answer", wrapHTTP(s.answerLessonCheck))
		api.GET("/rules/stats", wrapHTTP(s.ruleStats))
		api.GET("/content", s.contentSnapshot)
		api.GET("/rules", s.contentCollection("rules", "groups"))
		api.GET("/rules/:slug", s.contentItem("rules"))
		api.GET("/materials", s.contentCollection("materials"))
		api.GET("/materials/:slug", s.contentItem("materials"))
		api.GET("/hubs", s.contentCollection("hubs"))
		api.GET("/hubs/:slug", s.contentItem("hubs"))
		api.GET("/documents", s.contentCollection("documents"))
		api.GET("/documents/:slug", s.contentItem("documents"))
	}
	return router
}

func (s *Server) cors() gin.HandlerFunc {
	return func(c *gin.Context) {
		w, r := c.Writer, c.Request
		origin := r.Header.Get("Origin")
		if origin != "" {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			allowed := origin == scheme+"://"+r.Host
			for _, candidate := range s.Config.AllowedOrigins {
				if candidate == origin {
					allowed = true
					break
				}
			}
			if !allowed {
				WriteError(w, &APIError{Status: 403, Message: "Request origin is not allowed."})
				c.Abort()
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Expose-Headers", "X-Guest-Token, Retry-After")
		}
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Guest-Token, Prefer")
			w.WriteHeader(http.StatusNoContent)
			c.Abort()
			return
		}
		if r.Method == http.MethodPost && !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
			WriteError(w, &APIError{Status: 415, Message: "Use Content-Type: application/json."})
			c.Abort()
			return
		}
		c.Next()
	}
}

func (s *Server) loadContent() error {
	s.contentOnce.Do(func() {
		raw, err := os.ReadFile(filepath.Join(s.Config.DataRoot, "data/content.json"))
		if err != nil {
			s.contentErr = err
			return
		}
		s.contentErr = json.Unmarshal(raw, &s.contentData)
		if s.contentErr == nil {
			if rules, ok := s.contentData["rules"]; ok {
				s.contentData["rules"], s.contentAliases, s.contentErr = publicRules(rules)
			}
		}
	})
	return s.contentErr
}

func (s *Server) contentSnapshot(c *gin.Context) {
	if err := s.loadContent(); err != nil {
		WriteError(c.Writer, err)
		return
	}
	WriteJSON(c.Writer, 200, s.contentData)
}

func (s *Server) contentCollection(names ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := s.loadContent(); err != nil {
			WriteError(c.Writer, err)
			return
		}
		result := make(map[string]json.RawMessage, len(names))
		for _, name := range names {
			value, ok := s.contentData[name]
			if !ok {
				value = json.RawMessage("[]")
			}
			result[name] = value
		}
		WriteJSON(c.Writer, 200, result)
	}
}

func (s *Server) contentItem(name string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := s.loadContent(); err != nil {
			WriteError(c.Writer, err)
			return
		}
		var items []json.RawMessage
		if raw, ok := s.contentData[name]; ok {
			if err := json.Unmarshal(raw, &items); err != nil {
				WriteError(c.Writer, err)
				return
			}
		}
		slug := c.Param("slug")
		if name == "rules" && s.contentAliases[slug] != "" {
			slug = s.contentAliases[slug]
		}
		for _, raw := range items {
			var item struct {
				Slug string `json:"slug"`
			}
			if err := json.Unmarshal(raw, &item); err != nil {
				WriteError(c.Writer, err)
				return
			}
			if item.Slug == slug {
				WriteJSON(c.Writer, 200, raw)
				return
			}
		}
		WriteError(c.Writer, &APIError{Status: 404, Message: "Content not found."})
	}
}

func normalizeInput(input *TrainingInput, content *Content) error {
	bad := func(message string) error { return &APIError{Status: 400, Message: message} }
	if input.Provider == "" {
		input.Provider = "deepseek"
	}
	if input.TimeZone == "" {
		input.TimeZone = "UTC"
	}
	if _, err := time.LoadLocation(input.TimeZone); err != nil {
		return bad("Invalid time zone.")
	}
	if len(input.RuleIDs) < 1 || len(input.RuleIDs) > 50 || len(input.SectionIDs) > 300 || input.Count < 3 || input.Count > 50 {
		return bad("Choose valid rules, sections and 3–50 questions.")
	}
	seen := map[int]bool{}
	ids := []int{}
	for _, id := range input.RuleIDs {
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	input.RuleIDs = ids
	sections := map[string]int{}
	for _, id := range ids {
		found := false
		for _, rule := range content.Rules {
			if rule.ID == id {
				if rule.AITrainingOnly && input.Provider == "bank" {
					return bad("Choose an AI provider for notebook scenarios, or use the quick check on the lesson page.")
				}
				found = true
				for _, section := range rule.Sections {
					sections[section.ID] = id
				}
			}
		}
		if !found {
			return bad("Unknown grammar rule.")
		}
	}
	if input.Count < len(ids) {
		return bad("Choose at least one question per selected grammar rule.")
	}
	seenSections := map[string]bool{}
	sectionIDs := []string{}
	covered := map[int]bool{}
	for _, id := range input.SectionIDs {
		ruleID, ok := sections[id]
		if !ok || len(id) > 80 {
			return bad("A selected section does not belong to the chosen rules.")
		}
		covered[ruleID] = true
		if !seenSections[id] {
			seenSections[id] = true
			sectionIDs = append(sectionIDs, id)
		}
	}
	input.SectionIDs = sectionIDs
	if len(sectionIDs) > 0 {
		for _, id := range ids {
			if !covered[id] {
				return bad("Select a section for each selected rule.")
			}
		}
	}
	if err := normalizeSceneSelection(input); err != nil {
		return err
	}
	if input.Provider != "bank" && input.Provider != "deepseek" && input.Provider != "openai" {
		return bad("Choose a valid provider.")
	}
	return nil
}
func (s *Server) createTraining(w http.ResponseWriter, r *http.Request) {
	var request struct {
		TrainingInput
		QuoteID string `json:"quoteId"`
	}
	if err := DecodeJSON(w, r, &request); err != nil {
		WriteError(w, err)
		return
	}
	input := request.TrainingInput
	if err := normalizeInput(&input, s.Content); err != nil {
		WriteError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	// Quoted AI requests are checked atomically at admission. A retry of
	// the last allowed quote must still be able to recover its result.
	if input.Provider == "bank" || request.QuoteID == "" {
		var recent int
		if err = s.Store.DB.QueryRowContext(r.Context(), "SELECT count(*) FROM training_sessions WHERE owner_key=$1 AND created_at>now()-interval '1 hour'", identity.Owner).Scan(&recent); err != nil {
			WriteError(w, err)
			return
		}
		if recent >= 30 {
			WriteError(w, trainingLimit())
			return
		}
	}
	stats := []RuleAccuracy{}
	if identity.User != nil {
		stats, err = s.Store.Accuracy(r.Context(), identity.Owner, input.TimeZone)
		if err != nil {
			WriteError(w, err)
			return
		}
	}
	canonical := true
	for _, id := range input.RuleIDs {
		canonical = canonical && s.Content.canonicalRuleID(id) == id
	}
	if canonical {
		stats = s.Content.mergedAccuracy(stats)
	}
	input.Allocation, err = AllocateTrainingQuestions(input.RuleIDs, input.Count, stats)
	if err != nil {
		WriteError(w, err)
		return
	}
	if err = s.prepareTrainingVocabulary(r.Context(), &input); err != nil {
		WriteError(w, err)
		return
	}
	if input.Provider != "bank" {
		s.createTrialTraining(w, r, input, identity, request.QuoteID)
		return
	}
	session, err := s.generateTraining(r.Context(), input, identity, NewID())
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, 201, s.Generator.glossary.publicSession(session))
}
func (s *Server) generateTraining(ctx context.Context, input TrainingInput, identity Identity, id string) (*Session, error) {
	batch, err := s.generateBatch(ctx, input, identity.Owner, nil, nil)
	if err != nil {
		return nil, err
	}
	status := "complete"
	var plan *GenerationPlan
	questions := batch.questions
	if len(questions) < input.Count {
		status = "pending"
		plan = &GenerationPlan{Input: input, Allocation: input.Allocation, Vocabulary: batch.vocabulary, Remaining: batch.remaining, Deferred: batch.deferred, AwaitingStructure: batch.awaitingStructure}
	}
	session := &Session{ID: id, Owner: identity.Owner, RuleIDs: input.RuleIDs, SectionIDs: input.SectionIDs, Scene: input.Scene, Scenes: input.Scenes, CustomScene: input.CustomScene, Provider: input.Provider, Questions: questions, Attempts: []Attempt{}, CreatedAt: time.Now().UTC(), QuestionCount: input.Count, GenerationPlan: plan, GenerationStatus: status}
	if err = s.Store.SaveSession(ctx, session); err != nil {
		return nil, err
	}
	s.history.record(questions)
	return s.Store.GetSession(ctx, id, session.Owner)
}
func validID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}
func (s *Server) getTraining(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		WriteError(w, &APIError{Status: 404, Message: "Session not found."})
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	session, err := s.Store.GetSession(r.Context(), id, identity.Owner)
	if err != nil {
		WriteError(w, err)
		return
	}
	if session == nil {
		WriteError(w, &APIError{Status: 404, Message: "This session was not found in your practice history."})
		return
	}
	WriteJSON(w, 200, s.Generator.glossary.publicSession(session))
}
func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		WriteError(w, &APIError{Status: 404, Message: "Session not found."})
		return
	}
	var input struct {
		QuestionID string `json:"questionId"`
		Choice     *int   `json:"choice"`
	}
	if err := DecodeJSON(w, r, &input); err != nil {
		WriteError(w, err)
		return
	}
	if !validID(input.QuestionID) || input.Choice == nil || *input.Choice < 0 || *input.Choice > 3 {
		WriteError(w, &APIError{Status: 400, Message: "Select a valid answer."})
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	attempt, err := s.Store.SubmitAnswer(r.Context(), id, identity.Owner, input.QuestionID, *input.Choice)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, 200, s.Generator.glossary.graded(attempt))
}
func (s *Server) progress(w http.ResponseWriter, r *http.Request) {
	zone, err := studyLocation(r.URL.Query().Get("timeZone"))
	if err != nil {
		WriteError(w, err)
		return
	}
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	sessions, err := s.Store.ListSessions(r.Context(), identity.Owner)
	if err != nil {
		WriteError(w, err)
		return
	}
	stats, err := s.Store.Accuracy(r.Context(), identity.Owner, zone.String())
	if err != nil {
		WriteError(w, err)
		return
	}
	streak, err := s.Store.studyStreak(r.Context(), identity.Owner, zone, time.Now())
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"user": identity.User, "sessions": sessions, "stats": s.Content.mergedAccuracy(stats), "streak": streak})
}
func (s *Server) ruleStats(w http.ResponseWriter, r *http.Request) {
	identity, err := s.Auth.Identity(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	if identity.User == nil {
		WriteJSON(w, 200, map[string]any{"authenticated": false, "stats": []RuleAccuracy{}})
		return
	}
	zone := r.URL.Query().Get("timeZone")
	if zone == "" {
		zone = "UTC"
	}
	if _, err = time.LoadLocation(zone); err != nil {
		WriteError(w, &APIError{Status: 400, Message: "Invalid time zone."})
		return
	}
	stats, err := s.Store.Accuracy(r.Context(), identity.Owner, zone)
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteJSON(w, 200, map[string]any{"authenticated": true, "timeZone": zone, "stats": s.Content.mergedAccuracy(stats)})
}
