// responses-proxy: 把 OpenAI Responses API 请求转成 Chat Completions 转发给后端网关。
//
// 用途：codex 0.177+ 只支持 responses 协议；workbuddy 网关(127.0.0.1:7863)只有 chat
// 协议且带闭源面板。本代理监听独立端口，不碰后端账号池/面板，只做协议转换：
//   POST /v1/responses       → 转换 → POST 后端 /v1/chat/completions → 转回 responses
//   其他路径(GET /v1/models 等) → 原样反向代理到后端
//
// 参数：-listen :7864  -upstream http://127.0.0.1:7863
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

var upstream string
var ctyunURL string
var ctyunKey string

func main() {
	listen := flag.String("listen", ":7864", "listen address")
	up := flag.String("upstream", "http://127.0.0.1:7863", "backend gateway base URL")
	cty := flag.String("ctyun-url", "https://eaichat.ctyun.cn/ai/platform/v2/cp/openai", "ctyun responses base URL")
	ctyKey := flag.String("ctyun-key", "", "ctyun bearer token")
	flag.Parse()
	upstream = strings.TrimRight(*up, "/")
	ctyunURL = strings.TrimRight(*cty, "/")
	ctyunKey = *ctyKey

	log.SetFlags(log.LstdFlags)
	log.Printf("responses-proxy starting: listen=%s upstream=%s ctyun=%s (key set=%v)", *listen, upstream, ctyunURL, ctyunKey != "")

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/responses", handleResponses)
	mux.HandleFunc("/", handlePassthrough)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           mux,
		ReadHeaderTimeout: 30 * time.Second,
	}
	log.Printf("responses-proxy listening on %s", *listen)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("serve: %v", err)
	}
}

// handleResponses 转换 responses→chat，转发，再把 chat 结果转回 responses。
func handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeResponsesError(w, http.StatusMethodNotAllowed, "invalid_request", "POST required")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeResponsesError(w, http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	var req responsesRequest
	_ = json.Unmarshal(body, &req)

	// 路由：yzzs_codex/* 是天翼云(ctyunprovider)模型，原生支持 responses，
	// 直接转发到天翼云并换成它的 key；其余 cn:* 走本地 workbuddy chat 网关。
	if strings.HasPrefix(req.Model, "yzzs_codex/") {
		handleCtyunResponses(w, r, body, req)
		return
	}

	chatBody, ok := convertResponsesToChat(body)
	if !ok {
		writeResponsesError(w, http.StatusBadRequest, "invalid_request", "cannot convert responses request to chat")
		return
	}
	if dumpDir := os.Getenv("PROXY_DUMP_DIR"); dumpDir != "" {
		_ = os.WriteFile(dumpDir+"/last_chat.json", chatBody, 0o600)
		_ = os.WriteFile(dumpDir+"/last_responses.json", body, 0o600)
	}

	// 转发到后端 chat completions。
	reqURL := upstream + "/v1/chat/completions"
	outReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, reqURL, bytes.NewReader(chatBody))
	if err != nil {
		writeResponsesError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	outReq.Header.Set("Content-Type", "application/json")
	if auth := r.Header.Get("Authorization"); auth != "" {
		outReq.Header.Set("Authorization", auth)
	}
	// 后端强制返回非流式 JSON（convertResponsesToChat 已设 stream=false）。
	client := &http.Client{Timeout: 0} // 长请求不设总超时，靠 context 取消
	resp, err := client.Do(outReq)
	if err != nil {
		log.Printf("responses -> backend %s FAILED: %v", reqURL, err)
		writeResponsesError(w, http.StatusBadGateway, "upstream_error", "backend request failed: "+err.Error())
		return
	}
	log.Printf("responses model=%s stream=%v -> backend %d", req.Model, req.Stream, resp.StatusCode)
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		writeResponsesError(w, http.StatusBadGateway, "upstream_error", "read backend response: "+err.Error())
		return
	}
	if resp.StatusCode >= 400 {
		// 后端错误原样透传（鉴权/内容拦截/无健康账号等）。
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
		return
	}

	var chatResp map[string]any
	if json.Unmarshal(respBody, &chatResp) != nil {
		writeResponsesError(w, http.StatusBadGateway, "upstream_parse", "invalid chat response from backend")
		return
	}
	respObj := buildResponsesObject(chatResp, req)
	if req.Stream {
		writeResponsesSSE(w, respObj)
	} else {
		writeJSON(w, http.StatusOK, respObj)
	}
}

// handleCtyunResponses 把 yzzs_codex/* 模型的 responses 请求原样转发到天翼云。
// 天翼云原生支持 OpenAI Responses API，无需协议转换；仅替换鉴权 key。
func handleCtyunResponses(w http.ResponseWriter, r *http.Request, body []byte, req responsesRequest) {
	target := ctyunURL + "/responses"
	outReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		writeResponsesError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	outReq.Header.Set("Content-Type", "application/json")
	if ctyunKey != "" {
		outReq.Header.Set("Authorization", "Bearer "+ctyunKey)
	} else if auth := r.Header.Get("Authorization"); auth != "" {
		outReq.Header.Set("Authorization", auth)
	}
	client := &http.Client{Timeout: 0}
	resp, err := client.Do(outReq)
	if err != nil {
		log.Printf("ctyun responses %s FAILED: %v", target, err)
		writeResponsesError(w, http.StatusBadGateway, "upstream_error", "ctyun request failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	log.Printf("ctyun responses model=%s stream=%v -> %d", req.Model, req.Stream, resp.StatusCode)

	// 透传响应头（包含 SSE Content-Type），再逐字节复制 body。
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	_, _ = io.Copy(w, resp.Body)
}

// handlePassthrough 把非 responses 请求原样反向代理到后端（models/healthz 等）。
func handlePassthrough(w http.ResponseWriter, r *http.Request) {
	target := upstream + r.URL.RequestURI()
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	for k, vals := range r.Header {
		for _, v := range vals {
			outReq.Header.Add(k, v)
		}
	}
	client := &http.Client{Timeout: 0}
	resp, err := client.Do(outReq)
	if err != nil {
		log.Printf("passthrough %s %s -> %s FAILED: %v", r.Method, r.URL.RequestURI(), target, err)
		http.Error(w, "backend unavailable", http.StatusBadGateway)
		return
	}
	log.Printf("passthrough %s %s -> %d", r.Method, r.URL.RequestURI(), resp.StatusCode)
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	_, _ = io.Copy(w, resp.Body)
}

// 仅用于让 os 引用（Windows 服务场景下 stdout 重定向）。
var _ = os.Stdout
