package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultConcurrency = 9
	maxConcurrency     = 50
	queueTimeout       = 30 * time.Second
	workspaceHeader    = "X-OpenDesign-Workspace"
	concurrencyHeader  = "X-OpenDesign-Max-In-Flight"
)

var errConcurrencyConflict = errors.New("inconsistent OpenDesign concurrency limit for the same workspace")

type workspaceGate struct {
	slots chan struct{}
	users int
}

type workspaceLimiter struct {
	mu    sync.Mutex
	gates map[[32]byte]*workspaceGate
}

func workspaceKey(authorization, configuredWorkspace string) [32]byte {
	if configuredWorkspace != "" {
		return sha256.Sum256([]byte("workspace:" + configuredWorkspace))
	}
	return sha256.Sum256([]byte("key:" + authorization))
}

func concurrencyLimit(req *http.Request) (int, bool) {
	raw := strings.TrimSpace(req.Header.Get(concurrencyHeader))
	if raw == "" {
		return defaultConcurrency, true
	}
	limit, err := strconv.Atoi(raw)
	return limit, err == nil && limit >= 1 && limit <= maxConcurrency
}

func (l *workspaceLimiter) acquire(ctx context.Context, key [32]byte, limit int) (func(), error) {
	l.mu.Lock()
	gate := l.gates[key]
	if gate == nil {
		gate = &workspaceGate{slots: make(chan struct{}, limit)}
		if l.gates == nil {
			l.gates = make(map[[32]byte]*workspaceGate)
		}
		l.gates[key] = gate
	}
	if cap(gate.slots) != limit {
		l.mu.Unlock()
		return nil, errConcurrencyConflict
	}
	gate.users++
	l.mu.Unlock()

	forget := func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		gate.users--
		if gate.users == 0 {
			delete(l.gates, key)
		}
	}
	select {
	case gate.slots <- struct{}{}:
		release := func() {
			<-gate.slots
			forget()
		}
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	}
}
