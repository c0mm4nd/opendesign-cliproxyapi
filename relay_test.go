package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenDesignRoutes(t *testing.T) {
	tests := []struct {
		name           string
		status         int
		errorBody      string
		flashStatus    int
		stream         bool
		expectedStatus int
		expectedModels []string
	}{
		{"Eco accepted", 200, "", 200, false, 200, []string{ecoModel}},
		{"Eco quota exhausted", 429, "{\"error\":{\"code\":\"coding_plan_window_exhausted\"}}", 200, true, 200, []string{ecoModel, standardModel}},
		{"billing rejection", 402, "", 200, false, 200, []string{ecoModel, standardModel}},
		{"concurrency limit", 429, "{\"error\":{\"code\":\"too_many_concurrent_requests\"}}", 200, false, 429, []string{ecoModel}},
		{"authorization failure", 403, "{\"error\":{\"code\":\"permission_denied\"}}", 200, false, 403, []string{ecoModel}},
		{"shared quota exhausted", 429, "{\"error\":{\"message\":\"Coding Plan quota has been exceeded\"}}", 429, false, 429, []string{ecoModel, standardModel}},
	}
	for _, example := range tests {
		t.Run(example.name, func(t *testing.T) {
			var calls []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Model    string
					Stream   bool
					Messages []map[string]string
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				if request.Stream != example.stream || len(request.Messages) != 1 || request.Messages[0]["content"] != "example" {
					t.Errorf("request fields changed: %+v", request)
				}
				if r.Header.Get("Authorization") != "Bearer sk-amr-test" {
					t.Error("authorization was lost")
				}
				calls = append(calls, request.Model)
				status := example.status
				if request.Model == standardModel {
					status = example.flashStatus
				}
				if status == 200 && request.Stream {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, "data: {}\n\ndata: [DONE]\n\n")
					return
				}
				w.WriteHeader(status)
				io.WriteString(w, example.errorBody)
			}))
			defer upstream.Close()

			target, _ := url.Parse(upstream.URL)
			state := newObservations()
			relay := newRelay(target, upstream.Client().Transport, state)
			body, _ := json.Marshal(map[string]any{
				"model": standardModel, "stream": example.stream,
				"messages": []map[string]string{{"role": "user", "content": "example"}},
			})
			request := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(body)))
			request.Header.Set("Authorization", "Bearer sk-amr-test")
			response := httptest.NewRecorder()
			relay.ServeHTTP(response, request)
			if response.Code != example.expectedStatus || !reflect.DeepEqual(calls, example.expectedModels) {
				t.Fatalf("got status %d and calls %v", response.Code, calls)
			}
			if example.stream && response.Body.String() != "data: {}\n\ndata: [DONE]\n\n" {
				t.Fatalf("stream contents changed: %q", response.Body.String())
			}
			if example.name == "concurrency limit" && response.Body.String() != example.errorBody {
				t.Fatalf("upstream error was lost: %q", response.Body.String())
			}
			got := state.read()
			fallback := uint64(len(example.expectedModels) - 1)
			if got.EcoQuotaRejected != fallback || got.FlashFallbacks != fallback || got.OfficialQuotaAvailable {
				t.Fatalf("unexpected observations: %+v", got)
			}
		})
	}
}

func TestQuotaViewDoesNotInventRemainingBalance(t *testing.T) {
	raw := dispatch("quota.fetch", nil)
	var result struct {
		OK     bool
		Result struct {
			Groups  []any
			Summary []metric
		}
	}
	if json.Unmarshal(raw, &result) != nil || !result.OK || len(result.Result.Groups) != 0 || len(result.Result.Summary) != 7 {
		t.Fatalf("unexpected quota view: %s", raw)
	}
}

func TestContextFallback(t *testing.T) {
	const contextMessage = "Your request resulted in more tokens than this model's maximum context length allows. Please reduce the length of the messages or run compaction."
	const standardRejection = "{\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"Standard Flash also rejected the context\"}}"
	tests := []struct {
		name         string
		route        string
		ecoBody      string
		standardBody string
		stream       bool
		wantStatus   int
		wantFallback bool
	}{
		{"OpenAI context code", "/v1", "{\"error\":{\"code\":\"context_length_exceeded\"}}", "", false, 200, true},
		{"reported context message", "/v1", "{\"error\":{\"message\":\"" + contextMessage + "\"}}", "", false, 200, true},
		{"plain text before streaming", "/v1", contextMessage, "", true, 200, true},
		{"nested response error", "/v1", "{\"response\":{\"error\":{\"code\":\"context_window_exceeded\"}}}", "", false, 200, true},
		{"both models reject context", "/v1", contextMessage, standardRejection, false, 400, true},
		{"other bad request", "/v1", "{\"error\":{\"code\":\"invalid_request_error\",\"message\":\"Invalid tool choice\"}}", "", false, 400, false},
		{"output limit only", "/v1", "{\"error\":{\"message\":\"max_tokens is too large\"}}", "", false, 400, false},
		{"explicit Eco stays explicit", "/direct/v1", contextMessage, "", false, 400, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls []string
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					Model     string
					Stream    bool
					MaxTokens int `json:"max_tokens"`
					Messages  []map[string]string
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				if r.URL.Path != "/v1/chat/completions" || payload.Stream != test.stream || payload.MaxTokens != 321 ||
					len(payload.Messages) != 1 || payload.Messages[0]["content"] != "Preserve all input" {
					t.Errorf("request changed on %q: %+v", r.URL.Path, payload)
				}
				calls = append(calls, payload.Model)
				switch {
				case payload.Model == ecoModel:
					w.WriteHeader(400)
					io.WriteString(w, test.ecoBody)
				case test.standardBody != "":
					w.WriteHeader(400)
					io.WriteString(w, test.standardBody)
				case test.stream:
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, "data: {}\n\ndata: [DONE]\n\n")
				default:
					io.WriteString(w, "{\"ok\":true}")
				}
			}))
			defer host.Close()
			target, _ := url.Parse(host.URL)
			state := newObservations()
			relay := newRelay(target, host.Client().Transport, state)
			model := standardModel
			if test.route == "/direct/v1" {
				model = ecoModel
			}
			payload, _ := json.Marshal(map[string]any{
				"model": model, "max_tokens": 321, "stream": test.stream,
				"messages": []map[string]string{{"role": "user", "content": "Preserve all input"}},
			})
			req := httptest.NewRequest("POST", test.route+"/chat/completions", bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer sk-amr-test")
			resp := httptest.NewRecorder()
			relay.ServeHTTP(resp, req)

			wantModels := []string{ecoModel}
			var wantRejected uint64
			if test.wantFallback {
				wantModels = append(wantModels, standardModel)
				wantRejected = 1
			}
			if resp.Code != test.wantStatus || !reflect.DeepEqual(calls, wantModels) {
				t.Fatalf("got HTTP %d and upstream calls %v", resp.Code, calls)
			}
			stats := state.read()
			if stats.EcoQuotaRejected != 0 || stats.EcoContextRejected != wantRejected || stats.FlashFallbacks != wantRejected {
				t.Fatalf("unexpected observations: %+v", stats)
			}
			if test.wantStatus == 400 {
				body := test.ecoBody
				if test.wantFallback {
					body = test.standardBody
				}
				if resp.Body.String() != body {
					t.Errorf("response should preserve the final upstream error")
				}
			}
			if test.stream && resp.Body.String() != "data: {}\n\ndata: [DONE]\n\n" {
				t.Errorf("stream did not complete after fallback")
			}
		})
	}
}

func TestTierLimitRetriesTheSameModel(t *testing.T) {
	var attempts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != ecoModel {
			t.Errorf("unexpected model %q: %v", body.Model, err)
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, "{\"error\":{\"code\":\"tier_limit_exceeded\",\"message\":\"Plan concurrency limit exceeded\"}}")
			return
		}
		io.WriteString(w, "{\"ok\":true}")
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	state := newObservations()
	relay := newRelay(target, upstream.Client().Transport, state)
	request := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{\"model\":\"deepseek-v4.1-flash\"}"))
	request.Header.Set("Authorization", "Bearer sk-amr-test")
	response := httptest.NewRecorder()
	relay.ServeHTTP(response, request)
	got := state.read()
	if response.Code != 200 || attempts.Load() != 2 || got.TierLimitRejections != 1 || got.FlashFallbacks != 0 {
		t.Fatalf("unexpected result: HTTP %d, attempts %d, observations %+v", response.Code, attempts.Load(), got)
	}
}

func TestStreamingAndDirectCallsShareAWorkspaceSlot(t *testing.T) {
	started, finish := make(chan string, 2), make(chan struct{})
	closeStream := sync.OnceFunc(func() { close(finish) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get(workspaceHeader) != "" || r.Header.Get(concurrencyHeader) != "" {
			t.Error("unexpected upstream path or internal headers")
		}
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Model == ecoModel {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"started\":true}\n\n")
			w.(http.Flusher).Flush()
		}
		started <- body.Model
		if body.Model == ecoModel {
			select {
			case <-finish:
			case <-r.Context().Done():
			}
			io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
	defer upstream.Close()
	defer closeStream()
	target, _ := url.Parse(upstream.URL)
	relay := newRelay(target, upstream.Client().Transport, newObservations())
	run := func(path, model, key string) <-chan int {
		done := make(chan int, 1)
		go func() {
			body, _ := json.Marshal(map[string]string{"model": model})
			req := httptest.NewRequest("POST", path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set(workspaceHeader, "same-workspace")
			req.Header.Set(concurrencyHeader, "1")
			response := httptest.NewRecorder()
			relay.ServeHTTP(response, req)
			done <- response.Code
		}()
		return done
	}
	stream := run("/v1/chat/completions", standardModel, "sk-amr-test-a")
	select {
	case model := <-started:
		if model != ecoModel {
			t.Fatalf("unexpected first model %q", model)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the Eco stream did not start")
	}
	const directModel = "deepseek-v4-pro"
	explicit := run("/direct/v1/chat/completions", directModel, "sk-amr-test-b")
	select {
	case model := <-started:
		t.Fatalf("the direct model bypassed the active stream: %q", model)
	case <-time.After(50 * time.Millisecond):
	}
	closeStream()
	select {
	case model := <-started:
		if model != directModel {
			t.Fatalf("the direct route changed the model to %q", model)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the direct request did not leave the queue")
	}
	for _, result := range []<-chan int{stream, explicit} {
		select {
		case code := <-result:
			if code != 200 {
				t.Fatalf("unexpected response status %d", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the response did not finish")
		}
	}
}
