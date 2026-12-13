// Package server — OpenAI Responses API 兼容层。
//
// 上游 workbuddy 只提供 Chat Completions；codex 0.177+ 只发 Responses。
// 本文件把 /v1/responses 的请求转成等价的 chat 请求，复用既有 chatCompletions
// 管线（选号/轮转/降级/SSE 聚合），再把聚合结果转回 Responses 对象与 SSE 事件。
//
// 设计要点：
//   - 转换后强制 stream=false，让 chat 侧走 upstream.Aggregate，拿到完整的
//     content / reasoning_content / tool_calls（避免逐帧 SSE 转写的边界问题）。
//   - codex 请求 stream=true 时，把聚合结果拆成标准 Responses SSE 事件序列
//     （created → output_item.added/done → completed）回放。
//   - input 中的 function_call / function_call_output 映射为 assistant.tool_calls /
//     role=tool；reasoning 项忽略（chat 侧无对应输入）。
//   - 命名空间工具（type=namespace）展平为点号命名的 function 工具。
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// toolNameMap 记录「净化名 -> 原始名」。codex 的命名空间工具名带点号
// (multi_agent_v1.spawn_agent)，部分上游(deepseek-v4-pro)拒绝点号，
// 转 chat 时净化为下划线，响应 function_call 时再还原。
var toolNameMap sync.Map

func sanitizeToolName(name string) string {
	clean := strings.ReplaceAll(name, ".", "_")
	if clean != name {
		toolNameMap.Store(clean, name)
	}
	return clean
}

func restoreToolName(name string) string {
	if v, ok := toolNameMap.Load(name); ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return name
}

// writeJSON 代理侧的 JSON 写出（替代原 server 包的同名 helper）。
func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

// responsesRequest 只抽取转换所需字段，其余字段忽略（store / prompt_cache_key /
// previous_response_id / include 等为 codex 客户端元数据，下游 chat 不支持也无需）。
type responsesRequest struct {
	Model        string `json:"model"`
	Stream       bool   `json:"stream"`
	Instructions string `json:"instructions"`
}

// convertResponsesToChat 把 Responses 请求体转成 Chat Completions 请求体。
func convertResponsesToChat(body []byte) ([]byte, bool) {
	var in map[string]any
	if json.Unmarshal(body, &in) != nil {
		return nil, false
	}
	out := map[string]any{}
	if model, ok := in["model"]; ok {
		out["model"] = model
	}
	out["stream"] = false // 强制聚合，简化响应转换

	// tools：function 原样；namespace 展平为点号命名的 function。
	if tools, ok := in["tools"].([]any); ok {
		flat := make([]any, 0, len(tools))
		for _, t := range tools {
			tm, _ := t.(map[string]any)
			if tm == nil {
				continue
			}
			typ, _ := tm["type"].(string)
			switch typ {
			case "function":
				fnName, _ := tm["name"].(string)
				flat = append(flat, map[string]any{
					"type": "function",
					"function": map[string]any{
						"name":        sanitizeToolName(fnName),
						"description": tm["description"],
						"parameters":  tm["parameters"],
					},
				})
			case "namespace":
				ns, _ := tm["name"].(string)
				if subs, ok := tm["tools"].([]any); ok {
					for _, s := range subs {
						sm, _ := s.(map[string]any)
						if sm == nil {
							continue
						}
						sub, _ := sm["name"].(string)
						flat = append(flat, map[string]any{
							"type": "function",
							"function": map[string]any{
								"name":        sanitizeToolName(ns + "." + sub),
								"description": sm["description"],
								"parameters":  sm["parameters"],
							},
						})
					}
				}
			}
		}
		if len(flat) > 0 {
			out["tools"] = flat
		}
	}
	if tc, ok := in["tool_choice"]; ok {
		out["tool_choice"] = tc
	}
	// reasoning.effort → reasoning_effort
	if rsn, ok := in["reasoning"].(map[string]any); ok {
		if effort, ok := rsn["effort"].(string); ok && effort != "" {
			out["reasoning_effort"] = effort
		}
	}

	// messages：developer/system 合并为单一 system；function_call/_output 映射工具轮。
	var sysParts []string
	if instr, ok := in["instructions"].(string); ok && instr != "" {
		sysParts = append(sysParts, instr)
	}
	msgs := make([]any, 0)
	if input, ok := in["input"].([]any); ok {
		for _, it := range input {
			im, _ := it.(map[string]any)
			if im == nil {
				continue
			}
			typ, _ := im["type"].(string)
			if typ == "" {
				typ, _ = im["role"].(string)
			}
			switch typ {
			case "message":
				role, _ := im["role"].(string)
				content := flattenResponsesContent(im["content"])
				if role == "developer" || role == "system" {
					if s, ok := content.(string); ok && s != "" {
						sysParts = append(sysParts, s)
					}
					continue
				}
				msgs = append(msgs, map[string]any{"role": role, "content": content})
			case "function_call":
				name, _ := im["name"].(string)
				name = sanitizeToolName(name)
				callID, _ := im["call_id"].(string)
				if callID == "" {
					callID, _ = im["id"].(string)
				}
				args, _ := im["arguments"].(string)
				msgs = append(msgs, map[string]any{
					"role":    "assistant",
					"content": "",
					"tool_calls": []any{map[string]any{
						"id":   callID,
						"type": "function",
						"function": map[string]any{
							"name":      name,
							"arguments": args,
						},
					}},
				})
			case "function_call_output":
				callID, _ := im["call_id"].(string)
				output := ""
				switch v := im["output"].(type) {
				case string:
					output = v
				default:
					if b, e := json.Marshal(v); e == nil {
						output = string(b)
					}
				}
				msgs = append(msgs, map[string]any{
					"role":         "tool",
					"tool_call_id": callID,
					"content":      output,
				})
			case "reasoning":
				// chat 侧无推理输入形态，忽略（codex 会把加密推理回传，忽略即可）。
			}
		}
	}
	all := make([]any, 0, len(msgs)+1)
	if len(sysParts) > 0 {
		all = append(all, map[string]any{"role": "system", "content": strings.Join(sysParts, "\n\n")})
	}
	all = append(all, msgs...)
	out["messages"] = all

	b, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return b, true
}

// flattenResponsesContent 把 Responses content 数组转成 chat content（纯文本返回字符串，
// 含图片时返回多模态 parts 数组）。
func flattenResponsesContent(v any) any {
	arr, ok := v.([]any)
	if !ok {
		if s, ok := v.(string); ok {
			return s
		}
		return ""
	}
	parts := make([]any, 0, len(arr))
	allText := true
	for _, p := range arr {
		pm, _ := p.(map[string]any)
		if pm == nil {
			continue
		}
		typ, _ := pm["type"].(string)
		switch typ {
		case "input_text", "output_text", "text", "summary_text":
			txt, _ := pm["text"].(string)
			parts = append(parts, map[string]any{"type": "text", "text": txt})
		case "input_image":
			allText = false
			url, _ := pm["image_url"].(string)
			if url == "" {
				if d, ok := pm["image"].(string); ok {
					url = "data:image/png;base64," + d
				}
			}
			parts = append(parts, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": url},
			})
		}
	}
	if allText {
		var sb strings.Builder
		for _, p := range parts {
			pm, _ := p.(map[string]any)
			if txt, ok := pm["text"].(string); ok {
				sb.WriteString(txt)
			}
		}
		return sb.String()
	}
	return parts
}

// buildResponsesObject 把 chat.completion 聚合结果转成 Responses 对象。
func buildResponsesObject(chatResp map[string]any, req responsesRequest) map[string]any {
	model, _ := chatResp["model"].(string)
	if model == "" {
		model = req.Model
	}
	output := make([]any, 0)
	reasoningText := ""
	textContent := ""
	toolCalls := []any{}
	finishReason := "stop"
	if choices, ok := chatResp["choices"].([]any); ok && len(choices) > 0 {
		cm, _ := choices[0].(map[string]any)
		if fr, ok := cm["finish_reason"].(string); ok && fr != "" {
			finishReason = fr
		}
		if msg, ok := cm["message"].(map[string]any); ok {
			reasoningText, _ = msg["reasoning_content"].(string)
			textContent, _ = msg["content"].(string)
			if tcs, ok := msg["tool_calls"].([]any); ok {
				toolCalls = tcs
			}
		}
	}

	oi := 0
	if reasoningText != "" {
		output = append(output, map[string]any{
			"type":    "reasoning",
			"id":      "rs_" + responsesID(16),
			"summary": []any{map[string]any{"type": "summary_text", "text": reasoningText}},
		})
		oi++
	}
	if textContent != "" {
		output = append(output, map[string]any{
			"type":    "message",
			"id":      "msg_" + responsesID(16),
			"role":    "assistant",
			"status":  "completed",
			"content": []any{map[string]any{"type": "output_text", "text": textContent, "annotations": []any{}}},
		})
		oi++
	}
	for _, tc := range toolCalls {
		tcm, _ := tc.(map[string]any)
		id, _ := tcm["id"].(string)
		fn, _ := tcm["function"].(map[string]any)
		name, _ := fn["name"].(string)
		name = restoreToolName(name)
		args, _ := fn["arguments"].(string)
		output = append(output, map[string]any{
			"type":      "function_call",
			"id":        "fc_" + responsesID(16),
			"call_id":   id,
			"name":      name,
			"arguments": args,
			"status":    "completed",
		})
		oi++
	}

	status := "completed"
	obj := map[string]any{
		"id":                  "resp_" + responsesID(24),
		"object":              "response",
		"created_at":          time.Now().Unix(),
		"status":              status,
		"model":               model,
		"output":              output,
		"parallel_tool_calls": true,
		"tool_choice":         "auto",
		"tools":               []any{},
	}
	if finishReason == "length" {
		obj["status"] = "incomplete"
		obj["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	obj["usage"] = responsesUsage(chatResp["usage"])
	return obj
}

// responsesUsage 把 chat usage 的 prompt_tokens/completion_tokens 映射为 responses 命名。
func responsesUsage(v any) map[string]any {
	u := map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}
	um, ok := v.(map[string]any)
	if !ok {
		return u
	}
	pick := func(keys ...string) int64 {
		for _, k := range keys {
			switch n := um[k].(type) {
			case float64:
				return int64(n)
			case int64:
				return n
			case json.Number:
				if i, e := n.Int64(); e == nil {
					return i
				}
			}
		}
		return 0
	}
	in := pick("prompt_tokens", "input_tokens")
	out := pick("completion_tokens", "output_tokens")
	total := pick("total_tokens")
	if total == 0 {
		total = in + out
	}
	u["input_tokens"] = in
	u["output_tokens"] = out
	u["total_tokens"] = total
	return u
}

// writeResponsesSSE 把聚合好的 Responses 对象回放为标准 SSE 事件序列。
func writeResponsesSSE(w http.ResponseWriter, obj map[string]any) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	emit := func(event string, payload map[string]any) {
		data, err := json.Marshal(payload)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		if flusher != nil {
			flusher.Flush()
		}
	}

	respID, _ := obj["id"].(string)
	model, _ := obj["model"].(string)
	// created 用精简对象（output 为空、in_progress）。
	created := map[string]any{
		"id": respID, "object": "response", "created_at": obj["created_at"],
		"status": "in_progress", "model": model, "output": []any{},
	}
	emit("response.created", map[string]any{"type": "response.created", "response": created})

	output, _ := obj["output"].([]any)
	for idx, raw := range output {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		typ, _ := item["type"].(string)
		itemID, _ := item["id"].(string)
		emit("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": idx, "item": item,
		})
		switch typ {
		case "reasoning":
			if summary, ok := item["summary"].([]any); ok && len(summary) > 0 {
				first, _ := summary[0].(map[string]any)
				txt, _ := first["text"].(string)
				emit("response.reasoning_summary_text.delta", map[string]any{
					"type":    "response.reasoning_summary_text.delta",
					"item_id": itemID, "output_index": idx, "summary_index": 0, "delta": txt,
				})
			}
		case "message":
			if content, ok := item["content"].([]any); ok && len(content) > 0 {
				first, _ := content[0].(map[string]any)
				txt, _ := first["text"].(string)
				emit("response.output_text.delta", map[string]any{
					"type":    "response.output_text.delta",
					"item_id": itemID, "output_index": idx, "content_index": 0, "delta": txt,
				})
				emit("response.output_text.done", map[string]any{
					"type":    "response.output_text.done",
					"item_id": itemID, "output_index": idx, "content_index": 0, "text": txt,
				})
			}
		case "function_call":
			args, _ := item["arguments"].(string)
			emit("response.function_call_arguments.delta", map[string]any{
				"type":    "response.function_call_arguments.delta",
				"item_id": itemID, "output_index": idx, "delta": args,
			})
			emit("response.function_call_arguments.done", map[string]any{
				"type":    "response.function_call_arguments.done",
				"item_id": itemID, "output_index": idx, "arguments": args,
			})
		}
		emit("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": idx, "item": item,
		})
	}
	emit("response.completed", map[string]any{"type": "response.completed", "response": obj})
}

func writeResponsesError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": "api_error", "code": code},
	})
}

// responsesID 生成随机十六进制串，用于 resp_/msg_/rs_/fc_ 前缀后的 ID。
func responsesID(n int) string {
	b := make([]byte, (n+1)/2)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)[:n]
}
