package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	standardModel   = "deepseek-v4.1-flash"
	ecoModel        = "deepseek-v4.1-flash-eco"
	upstreamURL     = "https://amr-link.open-design.ai"
	maxRequestBytes = 50 << 20
	maxErrorBytes   = 64 << 10
)

type snapshot struct {
	Since                  time.Time
	EcoAccepted            uint64
	EcoQuotaRejected       uint64
	EcoContextRejected     uint64
	FlashFallbacks         uint64
	FlashAccepted          uint64
	LastEcoStatus          int
	LastEcoOutcome         string
	LastEcoAt              time.Time
	LastQuotaRejectionAt   time.Time
	LastFlashStatus        int
	LastFlashAt            time.Time
	TierLimitRejections    uint64
	QueueTimeouts          uint64
	OfficialQuotaAvailable bool
}

type observations struct {
	mu    sync.Mutex
	state snapshot
}

func newObservations() *observations {
	return &observations{state: snapshot{Since: time.Now().UTC()}}
}

func (o *observations) read() snapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.state
}

func (o *observations) recordEco(status int, outcome string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.state.LastEcoStatus = status
	o.state.LastEcoOutcome = outcome
	o.state.LastEcoAt = time.Now().UTC()
	switch outcome {
	case "accepted":
		o.state.EcoAccepted++
	case "quota_rejected":
		o.state.EcoQuotaRejected++
		o.state.LastQuotaRejectionAt = o.state.LastEcoAt
	case "context_rejected":
		o.state.EcoContextRejected++
	}
}

func (o *observations) recordFlash(status int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.state.FlashFallbacks++
	if status >= 200 && status < 300 {
		o.state.FlashAccepted++
	}
	o.state.LastFlashStatus = status
	o.state.LastFlashAt = time.Now().UTC()
}

func (o *observations) recordTierLimit() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.state.TierLimitRejections++
}

func (o *observations) recordQueueTimeout() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.state.QueueTimeouts++
}

type openDesignTransport struct {
	upstream http.RoundTripper
	observed *observations
	adaptive bool
}

func (t openDesignTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	original, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("read OpenDesign request: %w", err)
	}
	if !t.adaptive {
		return t.send(req, original)
	}
	var fields map[string]json.RawMessage
	var model string
	if json.Unmarshal(original, &fields) != nil || json.Unmarshal(fields["model"], &model) != nil || model != standardModel {
		return nil, fmt.Errorf("OpenDesign routing requires the Flash model")
	}
	fields["model"], _ = json.Marshal(ecoModel)
	ecoBody, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode Eco request: %w", err)
	}

	response, err := t.send(req, ecoBody)
	if err != nil {
		t.observed.recordEco(0, "transport_error")
		return nil, err
	}
	switch {
	case isQuotaRejection(response):
		t.observed.recordEco(response.StatusCode, "quota_rejected")
	case isContextRejection(response):
		t.observed.recordEco(response.StatusCode, "context_rejected")
	default:
		outcome := "upstream_error"
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			outcome = "accepted"
		}
		t.observed.recordEco(response.StatusCode, outcome)
		return response, nil
	}
	response.Body.Close()

	response, err = t.send(req, original)
	if err != nil {
		t.observed.recordFlash(0)
		return nil, err
	}
	t.observed.recordFlash(response.StatusCode)
	return response, nil
}

func (t openDesignTransport) send(req *http.Request, body []byte) (*http.Response, error) {
	const maxTierRetries = 3
	for attempt := 0; ; attempt++ {
		response, err := t.upstream.RoundTrip(withBody(req, body))
		if err != nil || !isTierLimitRejection(response) {
			return response, err
		}
		t.observed.recordTierLimit()
		delay := time.Duration(1<<attempt) * 250 * time.Millisecond
		if seconds, err := strconv.Atoi(response.Header.Get("Retry-After")); err == nil && seconds > 0 {
			if seconds > 3 {
				return response, nil
			}
			delay = max(delay, time.Duration(seconds)*time.Second)
		}
		if attempt == maxTierRetries {
			return response, nil
		}
		response.Body.Close()
		timer := time.NewTimer(delay)
		select {
		case <-req.Context().Done():
			timer.Stop()
			return nil, req.Context().Err()
		case <-timer.C:
		}
	}
}

func withBody(req *http.Request, body []byte) *http.Request {
	copy := req.Clone(req.Context())
	copy.Body = io.NopCloser(bytes.NewReader(body))
	copy.ContentLength = int64(len(body))
	copy.TransferEncoding = nil
	copy.Header.Del("Content-Length")
	return copy
}

func isQuotaRejection(response *http.Response) bool {
	if response.StatusCode == http.StatusPaymentRequired {
		return true
	}
	if response.StatusCode != http.StatusTooManyRequests && response.StatusCode != http.StatusForbidden {
		return false
	}
	for _, signal := range responseSignals(response) {
		if matchesQuotaSignal(signal) {
			return true
		}
	}
	return false
}

func isTierLimitRejection(response *http.Response) bool {
	if response.StatusCode != http.StatusBadRequest {
		return false
	}
	for _, signal := range responseSignals(response) {
		if strings.EqualFold(strings.TrimSpace(signal), "tier_limit_exceeded") {
			return true
		}
	}
	return false
}

func isContextRejection(response *http.Response) bool {
	if response.StatusCode != http.StatusBadRequest {
		return false
	}
	for _, signal := range responseSignals(response) {
		text := strings.ToLower(strings.TrimSpace(signal))
		switch text {
		case "context_length_exceeded", "context_window_exceeded", "context_too_large",
			"max_context_length_exceeded", "maximum_context_length_exceeded", "prompt_too_long":
			return true
		}
		if strings.Contains(text, "context window") || strings.Contains(text, "context length") {
			if strings.Contains(text, "exceed") || strings.Contains(text, "more tokens than") ||
				strings.Contains(text, "too long") || strings.Contains(text, "too large") ||
				(strings.Contains(text, "maximum context length") && strings.Contains(text, "tokens") && strings.Contains(text, "however")) {
				return true
			}
		}
	}
	return false
}

func responseSignals(response *http.Response) []string {
	original := response.Body
	prefix, err := io.ReadAll(io.LimitReader(original, maxErrorBytes))
	response.Body = replayBody{Reader: io.MultiReader(bytes.NewReader(prefix), original), Closer: original}
	if err != nil {
		return nil
	}

	type errorFields struct {
		Code    string
		Type    string
		Message string
	}
	var payload struct {
		errorFields
		Error    *errorFields
		Response *struct{ Error *errorFields }
	}
	if json.Unmarshal(prefix, &payload) != nil {
		text := strings.TrimSpace(string(prefix))
		if text != "" && !strings.ContainsAny(text[:1], "{[<") {
			return []string{text}
		}
		return nil
	}
	signals := []string{payload.Code, payload.Type, payload.Message}
	if payload.Error != nil {
		signals = append(signals, payload.Error.Code, payload.Error.Type, payload.Error.Message)
	}
	if payload.Response != nil && payload.Response.Error != nil {
		e := payload.Response.Error
		signals = append(signals, e.Code, e.Type, e.Message)
	}
	return signals
}

func matchesQuotaSignal(signal string) bool {
	normalized := strings.NewReplacer("_", " ", "-", " ").Replace(strings.ToLower(signal))
	if (strings.Contains(normalized, "quota") || strings.Contains(normalized, "coding plan window")) &&
		(strings.Contains(normalized, "exceed") || strings.Contains(normalized, "exhaust") || strings.Contains(normalized, "used up")) {
		return true
	}
	for _, phrase := range []string{
		"quota exceeded", "quota exhausted", "quota limit", "insufficient quota", "out of quota",
		"not enough quota", "credit limit", "insufficient credit", "credits exhausted", "out of credits",
		"credit exhausted", "insufficient balance", "balance exhausted", "budget exceeded",
		"usage limit reached", "usage window limit", "coding plan limit", "plan quota",
		"额度不足", "额度已用完", "额度耗尽", "余额不足",
	} {
		if strings.Contains(normalized, phrase) {
			return true
		}
	}
	return false
}

type replayBody struct {
	io.Reader
	io.Closer
}

func newRelay(target *url.URL, transport http.RoundTripper, observed *observations) http.Handler {
	newProxy := func(adaptive bool) *httputil.ReverseProxy {
		return &httputil.ReverseProxy{
			Rewrite: func(request *httputil.ProxyRequest) {
				request.SetURL(target)
				request.Out.Header.Del("Accept-Encoding")
				request.Out.Header.Del(workspaceHeader)
				request.Out.Header.Del(concurrencyHeader)
				request.Out.URL.Path = strings.TrimPrefix(request.Out.URL.Path, "/direct")
				request.Out.URL.RawPath = ""
			},
			Transport: openDesignTransport{upstream: transport, observed: observed, adaptive: adaptive},
			ErrorHandler: func(writer http.ResponseWriter, req *http.Request, err error) {
				if req.Context().Err() == nil {
					writeRelayError(writer, http.StatusBadGateway, "opendesign_transport_error", "OpenDesign transport error")
				}
			},
		}
	}
	adaptive, direct := newProxy(true), newProxy(false)
	var limiter workspaceLimiter
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(writer http.ResponseWriter, req *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	})
	handle := func(writer http.ResponseWriter, req *http.Request) {
		authorization := req.Header.Get("Authorization")
		if !strings.HasPrefix(authorization, "Bearer sk-amr-") {
			http.Error(writer, "OpenDesign inference key required", http.StatusUnauthorized)
			return
		}
		if req.ContentLength > maxRequestBytes {
			http.Error(writer, "OpenDesign request exceeds "+strconv.Itoa(maxRequestBytes)+" bytes", http.StatusRequestEntityTooLarge)
			return
		}
		limit, valid := concurrencyLimit(req)
		if !valid {
			writeRelayError(writer, http.StatusInternalServerError, "opendesign_concurrency_config", "Invalid OpenDesign concurrency limit")
			return
		}
		key := workspaceKey(authorization, strings.TrimSpace(req.Header.Get(workspaceHeader)))
		wait, cancel := context.WithTimeout(req.Context(), queueTimeout)
		release, err := limiter.acquire(wait, key, limit)
		cancel()
		if err != nil {
			switch {
			case errors.Is(err, errConcurrencyConflict):
				writeRelayError(writer, http.StatusInternalServerError, "opendesign_concurrency_config", err.Error())
			case req.Context().Err() == nil:
				observed.recordQueueTimeout()
				writer.Header().Set("Retry-After", "1")
				writeRelayError(writer, http.StatusTooManyRequests, "opendesign_queue_timeout", "Timed out waiting for an OpenDesign concurrency slot")
			}
			return
		}
		defer release()
		req.Body = http.MaxBytesReader(writer, req.Body, maxRequestBytes)
		if strings.HasPrefix(req.URL.Path, "/direct/") {
			direct.ServeHTTP(writer, req)
			return
		}
		adaptive.ServeHTTP(writer, req)
	}
	mux.HandleFunc("POST /v1/chat/completions", handle)
	mux.HandleFunc("POST /v1/responses/compact", handle)
	mux.HandleFunc("POST /direct/v1/chat/completions", handle)
	mux.HandleFunc("POST /direct/v1/responses/compact", handle)
	return mux
}

func writeRelayError(writer http.ResponseWriter, status int, code, message string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(map[string]any{
		"error": map[string]string{"message": message, "type": code, "code": code},
	})
}
