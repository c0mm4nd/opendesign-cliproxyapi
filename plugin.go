package main

import (
	_ "embed"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	name         = "opendesign-flash"
	provider     = "opendesign-auto"
	statusPath   = "/plugins/" + name + "/status"
	resourcePath = "/v0/resource/plugins/" + name + "/quota"
	relayAddress = "127.0.0.1:18317"
)

//go:embed status.html
var statusPage []byte

var (
	observed    = newObservations()
	lifecycle   sync.Mutex
	relayServer *http.Server
)

type rpcError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"http_status,omitempty"`
}

type envelope struct {
	OK     bool      `json:"ok"`
	Result any       `json:"result,omitempty"`
	Error  *rpcError `json:"error,omitempty"`
}

func reply(result any) []byte {
	encoded, err := json.Marshal(envelope{OK: true, Result: result})
	if err != nil {
		return errorEnvelope("encoding_error", "Failed to encode plugin response", 500)
	}
	return encoded
}

func errorEnvelope(code, message string, status int) []byte {
	encoded, _ := json.Marshal(envelope{Error: &rpcError{Code: code, Message: message, Status: status}})
	return encoded
}

func startRelay() error {
	lifecycle.Lock()
	defer lifecycle.Unlock()
	if relayServer != nil {
		return nil
	}

	listener, err := net.Listen("tcp4", relayAddress)
	if err != nil {
		return err
	}
	target, _ := url.Parse(upstreamURL)
	server := &http.Server{
		Handler:           newRelay(target, http.DefaultTransport, observed),
		ReadHeaderTimeout: 10 * time.Second,
	}
	relayServer = server
	go server.Serve(listener)
	return nil
}

func stopRelay() {
	lifecycle.Lock()
	defer lifecycle.Unlock()
	if relayServer != nil {
		relayServer.Close()
		relayServer = nil
	}
}

type metric struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Value  uint64 `json:"value"`
	Format string `json:"format"`
}

func quotaResult(state snapshot) map[string]any {
	return map[string]any{"summary": []metric{
		{"eco_accepted", "Eco requests accepted (local)", state.EcoAccepted, "number"},
		{"eco_quota_rejected", "Eco quota rejections (local)", state.EcoQuotaRejected, "number"},
		{"eco_context_rejected", "Eco context limit rejections (local)", state.EcoContextRejected, "number"},
		{"flash_fallbacks", "Flash fallback attempts (local)", state.FlashFallbacks, "number"},
		{"flash_accepted", "Flash fallbacks accepted (local)", state.FlashAccepted, "number"},
		{"tier_limit_rejections", "Upstream concurrency rejections (local)", state.TierLimitRejections, "number"},
		{"queue_timeouts", "Local concurrency queue timeouts", state.QueueTimeouts, "number"},
	}}
}

func dispatch(method string, raw []byte) []byte {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		if err := startRelay(); err != nil {
			return errorEnvelope("listen_failed", "OpenDesign loopback listener could not start", 500)
		}
		return reply(map[string]any{
			"schema_version": 1,
			"metadata": map[string]any{
				"Name": name, "Version": "0.1.2", "Author": "c0mm4nd",
				"GitHubRepository": "https://github.com/c0mm4nd/opendesign-cliproxyapi",
			},
			"capabilities": map[string]bool{"management_api": true, "quota_provider": true},
		})
	case "plugin.quiesce", "plugin.shutdown":
		stopRelay()
		return reply(struct{}{})
	case "quota.identifier":
		return reply(map[string]string{"identifier": provider})
	case "quota.describe":
		return reply(map[string]any{
			"supported_providers": []string{provider},
			"display_name":        "OpenDesign (local observations)",
			"supports_reset":      false,
		})
	case "quota.fetch":
		return reply(quotaResult(observed.read()))
	case "quota.reset":
		return errorEnvelope("not_supported", "OpenDesign quota can only be reset by OpenDesign", 405)
	case "management.register":
		return reply(map[string]any{
			"routes":    []map[string]string{{"Method": "GET", "Path": statusPath}},
			"resources": []map[string]string{{"Path": "/quota", "Menu": "OpenDesign 用量观测"}},
		})
	case "management.handle":
		var request struct{ Method, Path string }
		if json.Unmarshal(raw, &request) != nil || request.Method != http.MethodGet {
			return errorEnvelope("not_found", "Unknown OpenDesign management route", 404)
		}
		if request.Path == resourcePath {
			return reply(map[string]any{
				"StatusCode": 200,
				"Headers": http.Header{
					"Content-Type":            {"text/html; charset=utf-8"},
					"Content-Security-Policy": {"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; form-action 'none'; frame-ancestors 'self'"},
				},
				"Body": statusPage,
			})
		}
		if request.Path != "/v0/management"+statusPath {
			return errorEnvelope("not_found", "Unknown OpenDesign management route", 404)
		}
		body, _ := json.Marshal(observed.read())
		return reply(map[string]any{
			"StatusCode": 200,
			"Headers":    http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}},
			"Body":       body,
		})
	default:
		return errorEnvelope("unknown_method", "Unknown OpenDesign plugin method", 404)
	}
}
