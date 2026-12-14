//go:build capacity

// Run explicitly with the isolated setup in docs/ai-queue-capacity.md.
// Requires a disposable database whose name is exactly grammar_capacity.
package grammar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type capacityResponse struct {
	Status       int     `json:"status"`
	Milliseconds float64 `json:"milliseconds"`
	Error        string  `json:"error,omitempty"`
	Body         string  `json:"body,omitempty"`
}

func capacityCall(client *http.Client, method, url, guest string, body any) capacityResponse {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(raw))
	if err != nil {
		return capacityResponse{Error: err.Error()}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Prefer", "respond-async")
	}
	if guest != "" {
		req.Header.Set("X-Guest-Token", guest)
	}
	start := time.Now()
	response, err := client.Do(req)
	result := capacityResponse{}
	if err == nil {
		result.Status = response.StatusCode
		data, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		result.Body = string(data)
		err = readErr
	}
	if err != nil {
		result.Error = err.Error()
	}
	result.Milliseconds = float64(time.Since(start)) / float64(time.Millisecond)
	return result
}

func capacityPercentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sort.Float64s(values)
	return values[int(float64(len(values)-1)*p)]
}

// Exercise async admission, polling, and successful delivery with fixed local model latency.
func TestQueueProbe(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") != "postgresql://grammar_capacity@127.0.0.1:55439/grammar_capacity?sslmode=disable" {
		t.Fatal("requires the disposable local grammar_capacity database")
	}
	defer zerolog.SetGlobalLevel(zerolog.GlobalLevel())
	zerolog.SetGlobalLevel(zerolog.ErrorLevel)
	store, root := integrationStore(t)
	var database string
	if err := store.DB.QueryRow("select current_database()").Scan(&database); err != nil || database != "grammar_capacity" {
		t.Fatal("unexpected database", database, err)
	}
	store.DB.SetMaxOpenConns(10)
	store.DB.SetMaxIdleConns(5)
	store.DB.SetConnMaxLifetime(30 * time.Minute)
	var active, peak, calls atomic.Int64
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
		var request struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) != 2 {
			t.Error("invalid mock request", err)
			w.WriteHeader(400)
			return
		}
		delay := 250 * time.Millisecond
		if request.Messages[0].Content == expressionTaskPrompt || request.Messages[0].Content == expressionFeedbackPrompt {
			delay = time.Second
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		switch request.Messages[0].Content {
		case expressionTaskPrompt:
			task := expressionTaskFixture()
			var input struct {
				VocabularySeed []string `json:"vocabularySeed"`
			}
			_ = json.Unmarshal([]byte(request.Messages[1].Content), &input)
			if len(input.VocabularySeed) > 0 {
				word := input.VocabularySeed[0]
				found := false
				for _, existing := range task.Vocabulary {
					found = found || existing.Word == word
				}
				if !found {
					task.Vocabulary = append(task.Vocabulary, ExpressionWord{Word: word, Meaning: "Selected vocabulary for the mock scene"})
				}
			}
			writeExpressionModel(w, task)
		case expressionFeedbackPrompt:
			var input struct {
				LearnerText string `json:"learnerText"`
			}
			_ = json.Unmarshal([]byte(request.Messages[1].Content), &input)
			writeExpressionModel(w, expressionFeedbackFixture(input.LearnerText))
		case questionReviewPrompt:
			var data struct{ Questions []reviewQuestion }
			_ = json.Unmarshal([]byte(request.Messages[1].Content), &data)
			reports := []questionReview{}
			for _, q := range data.Questions {
				reports = append(reports, reviewFixture(q.Index, 0))
			}
			writeReviewAI(t, w, reports)
		default:
			d := parseDraft(t, request.Messages[1].Content)
			index := d.index()
			q := generationFixtureQuestions(index, index+1)[0]
			q.QuestionIndex = answerIndex(index)
			if len(d.ScenarioPlan) > 0 && len(d.ScenarioPlan[0].Vocabulary) > 0 {
				q.Sentence += " (" + d.ScenarioPlan[0].Vocabulary[0] + ")"
			}
			writeAI(t, w, []wireQuestion{q})
		}
	}))
	defer model.Close()
	cfg := Config{DataRoot: root, DeepSeekKey: "local-mock-only", DeepSeekBase: model.URL, DeepSeekModel: "capacity-mock-" + NewID(), RetentionDays: 7}
	g, err := LoadGenerator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	api := NewServer(cfg, store, g)
	api.StartAIQueue()
	defer api.StopAIQueue()
	server := httptest.NewServer(api.Handler())
	defer server.Close()
	if _, err = store.DB.Exec("INSERT INTO billing_prices(id,provider,model,batch_prices,currency,note,created_at) VALUES($1,'deepseek',$2,'[3,7,12,17,22]','CNY','local capacity mock',now()+interval '1 minute')", NewID(), cfg.DeepSeekModel); err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{MaxIdleConns: 1000, MaxIdleConnsPerHost: 1000, MaxConnsPerHost: 1000, DisableCompression: true}
	defer transport.CloseIdleConnections()

	output, err := os.OpenFile(os.Getenv("CAPACITY_RESULTS"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	emit := func(value any) {
		if err := json.NewEncoder(output).Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	emit(map[string]any{"type": "environment", "go": runtime.Version(), "cpu_count": runtime.NumCPU(), "gomaxprocs": runtime.GOMAXPROCS(0), "db_pool_max": 10, "database": "disposable PostgreSQL 17, shared_buffers=64MB", "real_provider": false, "memory_limit": "not applied", "http": "Go httptest HTTP/1.1 loopback, no Next.js/Nginx/TLS"})
	probe := func(scenario string, n int, timeout time.Duration) {
		t.Helper()
		peak.Store(0)
		calls.Store(0)
		kind := func(i int) string {
			if scenario != "mixed" {
				return scenario
			}
			if i%2 == 0 {
				return "training"
			}
			return "feedback"
		}
		guests := make([]string, n)
		paths := make([]string, n)
		bodies := make([]any, n)
		for i := range n {
			guests[i], err = newOpaqueToken()
			if err != nil {
				t.Fatal(err)
			}
			switch kind(i) {
			case "training":
				input := trialInput(5)
				input.Scene = "work"
				input.Scenes = []string{"work"}
				// Request quotes before timing. Actual training still traverses the
				// production reservation, generator, accounting and persistence.
				quote, quoteErr := api.newBillingQuote(context.Background(), Identity{Owner: "guest:" + tokenHash(guests[i])}, input, "", 0)
				if quoteErr != nil {
					t.Fatal(quoteErr)
				}
				paths[i] = "/api/v1/training"
				bodies[i] = trialCreate(input, quote.ID)
			case "expression":
				paths[i] = "/api/v1/expression"
				bodies[i] = ExpressionInput{RequestID: NewID(), Topic: "travel", Level: "B1", Provider: "deepseek", Language: "en"}
			case "feedback":
				input := ExpressionInput{RequestID: NewID(), Topic: "travel", Level: "B1", Provider: "deepseek", Language: "en"}
				practice, prepareErr := store.reserveExpression(context.Background(), "guest:"+tokenHash(guests[i]), input)
				if prepareErr != nil {
					t.Fatal(prepareErr)
				}
				practice.Task = ptrTask(expressionTaskFixture())
				if prepareErr = store.saveExpressionTask(context.Background(), practice); prepareErr != nil {
					t.Fatal(prepareErr)
				}
				paths[i] = "/api/v1/expression/" + practice.ID + "/feedback"
				bodies[i] = map[string]string{"text": "I can meet on Sunday."}
			}
		}
		before := store.DB.Stats()
		var maxInUse atomic.Int64
		stopSample := make(chan struct{})
		sampleDone := make(chan struct{})
		go func() {
			defer close(sampleDone)
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopSample:
					return
				case <-ticker.C:
					n := int64(store.DB.Stats().InUse)
					for {
						old := maxInUse.Load()
						if n <= old || maxInUse.CompareAndSwap(old, n) {
							break
						}
					}
				}
			}
		}()
		burstClient := &http.Client{Transport: transport, Timeout: timeout}
		responses := make([]capacityResponse, n)
		admission := make([]float64, n)
		accepted := atomic.Int64{}
		pollCalls := atomic.Int64{}
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-gate
				started := time.Now()
				resp := capacityCall(burstClient, http.MethodPost, server.URL+paths[i], guests[i], bodies[i])
				admission[i] = resp.Milliseconds
				var ticket struct{ JobID string }
				if resp.Status == 202 && json.Unmarshal([]byte(resp.Body), &ticket) == nil && validID(ticket.JobID) {
					accepted.Add(1)
					for resp.Status == 202 && time.Since(started) < 120*time.Second {
						time.Sleep(2 * time.Second)
						resp = capacityCall(burstClient, http.MethodGet, server.URL+"/api/v1/ai/jobs/"+ticket.JobID, guests[i], nil)
						pollCalls.Add(1)
					}
				}
				resp.Milliseconds = float64(time.Since(started)) / float64(time.Millisecond)
				responses[i] = resp
			}(i)
		}
		start := time.Now()
		close(gate)
		// Probe database-dependent and independent routes during AI work.
		time.Sleep(150 * time.Millisecond)
		readClient := &http.Client{Transport: transport, Timeout: time.Second}
		var health, progress, providers capacityResponse
		var reads sync.WaitGroup
		reads.Add(3)
		go func() { defer reads.Done(); health = capacityCall(readClient, "GET", server.URL+"/healthz", "", nil) }()
		go func() {
			defer reads.Done()
			progress = capacityCall(readClient, "GET", server.URL+"/api/v1/progress", guests[0], nil)
		}()
		go func() {
			defer reads.Done()
			providers = capacityCall(readClient, "GET", server.URL+"/api/v1/providers", "", nil)
		}()
		wg.Wait()
		elapsed := time.Since(start).Seconds()
		reads.Wait()
		close(stopSample)
		<-sampleDone
		statuses := map[int]int{}
		errors, successful, invalid := 0, 0, 0
		durations := []float64{}
		successDurations := []float64{}
		firstError := ""
		for i, response := range responses {
			statuses[response.Status]++
			durations = append(durations, response.Milliseconds)
			if response.Error != "" {
				errors++
				if firstError == "" {
					firstError = response.Error
				}
			}
			if response.Status == 200 || response.Status == 201 {
				var value map[string]json.RawMessage
				ok := json.Unmarshal([]byte(response.Body), &value) == nil && len(value["id"]) > 0
				switch kind(i) {
				case "training":
					ok = ok && string(value["generatedCount"]) == "5"
				case "expression":
					ok = ok && len(value["task"]) > 4
				case "feedback":
					ok = ok && len(value["feedback"]) > 4 && string(value["reviewCount"]) == "1"
				}
				if !ok {
					invalid++
				} else {
					successful++
					successDurations = append(successDurations, response.Milliseconds)
				}
			} else if firstError == "" && response.Status != 429 {
				firstError = response.Body
			}
		}
		after := store.DB.Stats()
		for _, r := range []*capacityResponse{&health, &progress, &providers} {
			r.Body = ""
		}
		emit(map[string]any{"type": "async_burst", "accepted": accepted.Load(), "poll_calls": pollCalls.Load(), "submit_p95_ms": capacityPercentile(admission, .95), "submit_p99_ms": capacityPercentile(admission, .99), "submit_max_ms": capacityPercentile(admission, 1), "scenario": scenario, "requests": n, "elapsed_s": elapsed, "client_deadline_s": timeout.Seconds(), "question_call_delay_ms": 250, "expression_call_delay_ms": 1000, "successful": successful, "successful_qps": float64(successful) / elapsed, "statuses": statuses, "transport_errors": errors, "invalid_successes": invalid, "first_error": firstError, "p95_all_ms": capacityPercentile(durations, .95), "p99_all_ms": capacityPercentile(durations, .99), "p99_success_ms": capacityPercentile(successDurations, .99), "peak_model_calls": peak.Load(), "model_calls": calls.Load(), "max_db_in_use": maxInUse.Load(), "pool_wait_count": after.WaitCount - before.WaitCount, "pool_wait_total_ms": (after.WaitDuration - before.WaitDuration).Milliseconds(), "during_load": map[string]capacityResponse{"healthz": health, "progress": progress, "providers": providers}})
		fmt.Printf("capacity: %s n=%d success=%d statuses=%v errors=%d model_peak=%d db_peak=%d\n", scenario, n, successful, statuses, errors, peak.Load(), maxInUse.Load())
		if successful != n || int(accepted.Load()) != n || progress.Status != 200 || health.Status != 200 || providers.Status != 200 || peak.Load() > int64(api.Config.AIConcurrency) {
			t.Errorf("%s/%d failed acceptance checks", scenario, n)
		}
		// Canceled handlers can spend up to five seconds releasing billing
		// reservations; wait for this burst's connections before the next one.
		deadline := time.Now().Add(8 * time.Second)
		for store.DB.Stats().InUse > 0 || active.Load() > 0 {
			if time.Now().After(deadline) {
				t.Fatal("probe did not drain")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	for _, n := range []int{10, 100, 500} {
		probe("training", n, 5*time.Second)
	}
	for _, scenario := range []string{"expression", "feedback", "mixed"} {
		for _, n := range []int{100, 500} {
			probe(scenario, n, 5*time.Second)
		}
	}
}
