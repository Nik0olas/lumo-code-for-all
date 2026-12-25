package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

func buildLumoBody(openReq []byte, clientType, reasoning string) ([]byte, error) {
	var raw map[string]any
	if err := json.Unmarshal(openReq, &raw); err != nil {
		return nil, fmt.Errorf("invalid request body: %w", err)
	}

	lumo := map[string]any{}
	if prev, ok := raw["lumo"].(map[string]any); ok {
		for k, v := range prev {
			lumo[k] = v
		}
	}
	lumo["client_type"] = clientType
	raw["lumo"] = lumo

	effort := reasoning
	if v, ok := raw["reasoning_effort"].(string); ok && v != "" {
		effort = v
	} else if r, ok := raw["reasoning"].(map[string]any); ok {
		if e, ok := r["effort"].(string); ok && e != "" {
			effort = e
		}
	}
	if effort != "" {
		raw["reasoning_effort"] = mapEffort(effort)
	} else {
		delete(raw, "reasoning_effort")
	}

	raw["stream"] = true
	raw["stream_options"] = map[string]any{"include_usage": true}

	return json.Marshal(raw)
}

func mapEffort(e string) string {
	switch strings.ToLower(strings.TrimSpace(e)) {
	case "none", "off", "minimal":
		return "none"
	case "low", "medium":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "max", "ultra":
		return "max"
	default:
		return "medium"
	}
}

type streamAggregator struct {
	id      string
	object  string
	created int64
	model   string

	pendingCalls map[int]*pendingToolCall
	callOrder    []int
	decryptArgs  func(string) (string, error)
}

type pendingToolCall struct {
	id   strings.Builder
	name strings.Builder
	args strings.Builder
}

func (a *streamAggregator) chunk(delta map[string]any) map[string]any {
	return map[string]any{
		"id":      a.id,
		"object":  "chat.completion.chunk",
		"created": a.created,
		"model":   a.model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": nil,
		}},
	}
}

func lumoChunkToOpenAI(data []byte, agg *streamAggregator) ([]map[string]any, error) {
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, fmt.Errorf("bad upstream SSE payload: %w", err)
	}

	if e, ok := v["error"].(map[string]any); ok && e != nil {
		msg, _ := e["message"].(string)
		if msg == "" {
			msg = "upstream stream error"
		}
		return nil, fmt.Errorf("upstream stream error: %s", msg)
	}
	if obj, _ := v["object"].(string); obj == "lumo.image_data" || obj == "chat.tool_call" {
		return nil, nil
	}

	var out []map[string]any

	if m, ok := v["model"].(string); ok && m != "" {
		agg.model = m
	}

	if u, ok := v["usage"].(map[string]any); ok && u != nil {
		out = append(out, map[string]any{
			"id":      agg.id,
			"object":  "chat.completion.chunk",
			"created": agg.created,
			"model":   agg.model,
			"choices": []any{},
			"usage":   normalizeUsage(u),
		})
	}

	choices, _ := v["choices"].([]any)
	if len(choices) == 0 {
		return out, nil
	}
	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		return out, nil
	}

	delta, _ := choice["delta"].(map[string]any)

	if delta != nil {
		out = append(out, deltaChunks(delta, agg)...)
	}

	if s, ok := choice["finish_reason"].(string); ok && s != "" {
		out = append(out, agg.flushToolCalls()...)
		out = append(out, map[string]any{
			"id":      agg.id,
			"object":  "chat.completion.chunk",
			"created": agg.created,
			"model":   agg.model,
			"choices": []any{map[string]any{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": mapFinishReason(s),
			}},
		})
	}
	return out, nil
}

func deltaChunks(delta map[string]any, agg *streamAggregator) []map[string]any {
	var out []map[string]any

	target, _ := delta["target"].(string)
	enc, _ := delta["encrypted"].(bool)

	reasoned := false
	if rc, ok := delta["reasoning_content"].(string); ok && rc != "" {
		out = append(out, agg.chunk(map[string]any{"reasoning_content": rc}))
		reasoned = true
	}
	if r, ok := delta["reasoning"].(string); ok && r != "" && !reasoned {
		out = append(out, agg.chunk(map[string]any{"reasoning_content": r}))
	}

	if c, ok := delta["content"].(string); ok && c != "" {
		if target == "reasoning" {
			out = append(out, agg.chunk(map[string]any{"reasoning_content": c}))
		} else if !enc {
			out = append(out, agg.chunk(map[string]any{"content": c}))
		}
	}

	if tcs, ok := delta["tool_calls"].([]any); ok {
		for _, tcAny := range tcs {
			tc, ok := tcAny.(map[string]any)
			if !ok {
				continue
			}
			idx := 0
			if f, ok := tc["index"].(float64); ok {
				idx = int(f)
			}
			pending := agg.pendingCall(idx)
			if id, ok := tc["id"].(string); ok && id != "" {
				pending.id.WriteString(id)
			}
			if fn, ok := tc["function"].(map[string]any); ok {
				if n, ok := fn["name"].(string); ok && n != "" {
					pending.name.WriteString(n)
				}
				if a, ok := fn["arguments"].(string); ok {
					pending.args.WriteString(a)
				}
			}
		}
	}

	return out
}

func (agg *streamAggregator) pendingCall(idx int) *pendingToolCall {
	if agg.pendingCalls == nil {
		agg.pendingCalls = map[int]*pendingToolCall{}
	}
	if _, seen := agg.pendingCalls[idx]; !seen {
		agg.pendingCalls[idx] = &pendingToolCall{}
		agg.callOrder = append(agg.callOrder, idx)
	}
	return agg.pendingCalls[idx]
}

func (agg *streamAggregator) flushToolCalls() []map[string]any {
	if len(agg.callOrder) == 0 {
		return nil
	}
	calls := make([]any, 0, len(agg.callOrder))
	for _, idx := range agg.callOrder {
		p := agg.pendingCalls[idx]
		args := p.args.String()
		if args == "" {
			args = "{}"
		}
		if agg.decryptArgs != nil && !json.Valid([]byte(args)) {
			if plain, err := agg.decryptArgs(args); err == nil {
				args = plain
			}
		}
		id := p.id.String()
		if id == "" {
			id = fmt.Sprintf("call_%d", idx)
		}
		calls = append(calls, map[string]any{
			"index": idx,
			"id":    id,
			"type":  "function",
			"function": map[string]any{
				"name":      p.name.String(),
				"arguments": args,
			},
		})
	}
	agg.callOrder = nil
	agg.pendingCalls = nil
	return []map[string]any{agg.chunk(map[string]any{"tool_calls": calls})}
}

func mapFinishReason(reason string) any {
	switch reason {
	case "stop":
		return "stop"
	case "length":
		return "length"
	case "tool_calls":
		return "tool_calls"
	case "content_filter":
		return "content_filter"
	default:
		return "stop"
	}
}

func normalizeUsage(u map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens"} {
		if v, ok := u[k]; ok {
			out[k] = v
		}
	}
	if rl, ok := u["remaining_limits"].(map[string]any); ok {
		out["remaining_limits"] = rl
	}
	return out
}

type aggregateAccumulator struct {
	id           string
	created      int64
	model        string
	content      strings.Builder
	reasoning    strings.Builder
	toolCalls    []map[string]any
	finishReason string
	usage        map[string]any
}

func (acc *aggregateAccumulator) observe(chunk map[string]any) {
	if fr, ok := chunk["choices"].([]any); ok && len(fr) > 0 {
		if c, ok := fr[0].(map[string]any); ok {
			if reason := c["finish_reason"]; reason != nil {
				acc.finishReason, _ = reason.(string)
			}
			delta, _ := c["delta"].(map[string]any)
			if text, ok := delta["content"].(string); ok {
				acc.content.WriteString(text)
			}
			if rsn, ok := delta["reasoning_content"].(string); ok {
				acc.reasoning.WriteString(rsn)
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				acc.mergeToolCalls(tcs)
			}
		}
	}
	if u, ok := chunk["usage"].(map[string]any); ok && u != nil {
		acc.usage = u
	}
}

func (acc *aggregateAccumulator) mergeToolCalls(incoming []any) {
	for _, tcAny := range incoming {
		tc, ok := tcAny.(map[string]any)
		if !ok {
			continue
		}
		idx := 0
		if i, ok := tc["index"].(float64); ok {
			idx = int(i)
		}
		for len(acc.toolCalls) <= idx {
			acc.toolCalls = append(acc.toolCalls, map[string]any{
				"id": "", "type": "function",
				"function": map[string]any{"name": "", "arguments": ""},
			})
		}
		entry := acc.toolCalls[idx]
		if id, ok := tc["id"].(string); ok && id != "" {
			entry["id"] = id
		}
		fn := entry["function"].(map[string]any)
		if fnMap, ok := tc["function"].(map[string]any); ok {
			if name, ok := fnMap["name"].(string); ok && name != "" {
				fn["name"] = name
			}
			if args, ok := fnMap["arguments"].(string); ok {
				prev, _ := fn["arguments"].(string)
				fn["arguments"] = prev + args
			}
		}
	}
}

func (acc *aggregateAccumulator) result() map[string]any {
	msg := map[string]any{"role": "assistant"}
	if c := acc.content.String(); c != "" {
		msg["content"] = c
	} else if acc.toolCalls != nil {
		msg["content"] = nil
	}
	if r := acc.reasoning.String(); r != "" {
		msg["reasoning_content"] = r
	}
	if len(acc.toolCalls) > 0 {
		calls := make([]any, len(acc.toolCalls))
		for i, tc := range acc.toolCalls {
			calls[i] = tc
		}
		msg["tool_calls"] = calls
	}
	if acc.finishReason == "" {
		if len(acc.toolCalls) > 0 {
			acc.finishReason = "tool_calls"
		} else {
			acc.finishReason = "stop"
		}
	}
	out := map[string]any{
		"id":      acc.id,
		"object":  "chat.completion",
		"created": acc.created,
		"model":   acc.model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       msg,
			"finish_reason": acc.finishReason,
		}},
	}
	if acc.usage != nil {
		out["usage"] = acc.usage
	}
	return out
}
