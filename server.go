package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const fallbackModelsJSON = `{
  "object": "list",
  "data": [
    {"id": "lumo-lite",  "object": "model", "owned_by": "proton", "name": "Lumo 2.0 Lite", "context_length": 128000, "capabilities": {"vision": true, "function_calling": true}},
    {"id": "lumo-max",   "object": "model", "owned_by": "proton", "name": "Lumo 2.0 Max",  "context_length": 128000, "capabilities": {"vision": true, "function_calling": true}},
    {"id": "apertus-15", "object": "model", "owned_by": "proton", "name": "Apertus 1.5",   "context_length": 128000, "capabilities": {"function_calling": true}}
  ]
}`

type server struct {
	mu              sync.Mutex
	remainingLimits any
	up              *upstream
	localKey        string
	clientType      string
}

func (s *server) recordUsage(u map[string]any) {
	if rl, ok := u["remaining_limits"]; ok {
		s.mu.Lock()
		s.remainingLimits = rl
		s.mu.Unlock()
	}
}

func (s *server) health() map[string]any {
	h := map[string]any{"status": "ok"}
	s.mu.Lock()
	if s.remainingLimits != nil {
		h["remaining_limits"] = s.remainingLimits
	} else {
		h["remaining_limits"] = nil
	}
	s.mu.Unlock()
	return h
}

func openAIError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "upstream_error",
			"code":    status,
		},
	})
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": "invalid local API key", "type": "invalid_request_error"},
	})
}

func (s *server) checkLocalAuth(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(h, "Bearer ")
	if !ok || strings.TrimSpace(token) == "" {
		return s.localKey == ""
	}
	return s.localKey == "" || subtleEqual(token, s.localKey)
}

func subtleEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *server) handleModels(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	resp, err := s.up.models(ctx)
	if err != nil {
		log.Printf("models: %v", err)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(fallbackModelsJSON))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		drainAndClose(resp)
		log.Printf("models: upstream HTTP %d; serving fallback list", resp.StatusCode)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(fallbackModelsJSON))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.Copy(w, resp.Body)
}

func (s *server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if !s.checkLocalAuth(r) {
		unauthorized(w)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		openAIError(w, http.StatusBadRequest, "could not read the request body")
		return
	}

	lumoBody, err := buildLumoBody(body, s.clientType, "")
	if err != nil {
		openAIError(w, http.StatusBadRequest, err.Error())
		return
	}

	u2l, err := newU2LEncryption()
	if err != nil {
		openAIError(w, http.StatusInternalServerError, "could not initialize encryption")
		return
	}
	encBody, err := encryptU2LRequest(lumoBody, u2l)
	if err != nil {
		openAIError(w, http.StatusInternalServerError, err.Error())
		return
	}

	wantStream := wantsStream(body)

	resp, err := s.up.chatCompletions(r.Context(), encBody)
	if err != nil {
		log.Printf("chat: %v", err)
		var ended *sessionEndedError
		if errors.As(err, &ended) {
			openAIError(w, http.StatusUnauthorized, err.Error())
		} else {
			openAIError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		log.Printf("chat: upstream HTTP %d: %s", resp.StatusCode, truncated(string(raw)))
		openAIError(w, mapUpstreamStatus(resp.StatusCode), upstreamMessage(raw, resp.StatusCode))
		return
	}

	if wantStream {
		s.streamToClient(w, resp, u2l)
		return
	}
	s.aggregateToClient(w, resp, u2l)
}

func wantsStream(body []byte) bool {
	var probe struct {
		Stream bool `json:"stream"`
	}
	return json.Unmarshal(body, &probe) == nil && probe.Stream
}

func mapUpstreamStatus(status int) int {
	switch {
	case status == http.StatusUnauthorized:
		return http.StatusUnauthorized
	case status == http.StatusForbidden:
		return http.StatusForbidden
	case status == http.StatusTooManyRequests:
		return http.StatusTooManyRequests
	case status >= 400 && status < 500:
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

func upstreamMessage(raw []byte, status int) string {
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err == nil {
		if e, ok := v["error"].(map[string]any); ok {
			if m, ok := e["message"].(string); ok && m != "" {
				return m
			}
		}
		if m, ok := v["message"].(string); ok && m != "" {
			return m
		}
		if m, ok := v["Error"].(string); ok && m != "" {
			if code, ok := v["Code"].(float64); ok {
				return fmt.Sprintf("%s (code %d)", m, int64(code))
			}
			return m
		}
	}
	return truncated(string(raw))
}

func (s *server) streamToClient(w http.ResponseWriter, resp *http.Response, u2l *u2lEncryption) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		openAIError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	agg := &streamAggregator{
		id:      newCompletionID(),
		created: time.Now().Unix(),
		model:   "lumo",
		decryptArgs: func(s string) (string, error) {
			plain, err := u2l.decryptChunk(s)
			if err != nil {
				return "", err
			}
			return string(plain), nil
		},
	}
	scanner := sseScanner(resp.Body)
	for {
		payload, ok, err := scanner.next()
		if err != nil {
			log.Printf("chat: upstream stream error: %v", err)
			return
		}
		if !ok {
			return
		}
		if strings.TrimSpace(payload) == "[DONE]" {
			for _, c := range agg.flushToolCalls() {
				emitChunk(w, flusher, c)
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
			flusher.Flush()
			return
		}
		decrypted, derr := decryptLumoDelta([]byte(payload), u2l)
		if derr != nil {
			log.Printf("chat: %v", derr)
			continue
		}
		chunks, err := lumoChunkToOpenAI(decrypted, agg)
		if err != nil {
			log.Printf("chat: %v", err)
			continue
		}
		for _, c := range chunks {
			if u, ok := c["usage"].(map[string]any); ok {
				s.recordUsage(u)
			}
			emitChunk(w, flusher, c)
		}
	}
}

func newCompletionID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "chatcmpl-" + hex.EncodeToString(b)
}

func (s *server) aggregateToClient(w http.ResponseWriter, resp *http.Response, u2l *u2lEncryption) {
	agg := &streamAggregator{
		id:      newCompletionID(),
		created: time.Now().Unix(),
		model:   "lumo",
		decryptArgs: func(s string) (string, error) {
			plain, err := u2l.decryptChunk(s)
			if err != nil {
				return "", err
			}
			return string(plain), nil
		},
	}
	acc := &aggregateAccumulator{id: agg.id, created: agg.created}
	scanner := sseScanner(resp.Body)
	for {
		payload, ok, err := scanner.next()
		if err != nil {
			log.Printf("chat: upstream stream error: %v", err)
			break
		}
		if !ok {
			break
		}
		if strings.TrimSpace(payload) == "[DONE]" {
			for _, c := range agg.flushToolCalls() {
				acc.observe(c)
			}
			break
		}
		decrypted, derr := decryptLumoDelta([]byte(payload), u2l)
		if derr != nil {
			log.Printf("chat: %v", derr)
			break
		}
		chunks, err := lumoChunkToOpenAI(decrypted, agg)
		if err != nil {
			log.Printf("chat: %v", err)
			break
		}
		for _, c := range chunks {
			acc.observe(c)
		}
	}
	if acc.usage != nil {
		s.recordUsage(acc.usage)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(acc.result())
}

func emitChunk(w http.ResponseWriter, flusher http.Flusher, c map[string]any) {
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	if _, werr := fmt.Fprintf(w, "data: %s\n\n", b); werr != nil {
		log.Printf("chat: client disconnected: %v", werr)
	}
	flusher.Flush()
}
