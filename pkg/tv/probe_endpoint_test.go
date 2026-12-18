package tv_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/chaterm/token-verifier/pkg/tv"
)

// thinkingDisabledOverrides 端点上常见的「关闭思考」写法（Claude 5.5 等常开思考
// 模型会 400 拒绝它：requires adaptive thinking; omit thinking or use ...）。
func thinkingDisabledOverrides() map[string]any {
	return map[string]any{"thinking": map[string]any{"type": "disabled"}}
}

func anthropicTarget(baseURL string, disabled map[string]any) tv.TargetConfig {
	return tv.TargetConfig{
		BaseURL: baseURL,
		Model:   "claude-opus-5-5",
		Protocols: []tv.ProtocolConfig{{
			ID:           "anthropic-messages",
			Weight:       1,
			Capabilities: tv.Capabilities{Stream: true, Tools: true, Thinking: true, Present: true},
			Transport:    tv.TransportMix{NonStream: 1},
			Thinking:     tv.ThinkingBlock{Disabled: tv.ThinkingMode{BodyOverrides: disabled}},
		}},
	}
}

func anthropicOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"content": []map[string]any{{"type": "text", "text": "Hello TV-Watch"}},
		"usage":   map[string]any{"input_tokens": 12, "output_tokens": 4},
	})
}

// 常开思考模型会 400/422 拒绝任何「关闭思考」写法。探活必须回退为完全不发思考
// 参数再试一次 —— 端点可达就不该被自己的方言判成不可用。
func TestProbeEndpointFallsBackToOmitWhenDisabledDialectRejected(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			var bodies []map[string]any

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				bodies = append(bodies, body)
				mu.Unlock()
				if _, ok := body["thinking"]; ok {
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":{"message":"claude-opus-5-5 requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort"}}`))
					return
				}
				anthropicOK(w)
			}))
			defer srv.Close()

			items, err := tv.ProbeEndpoint(context.Background(), anthropicTarget(srv.URL, thinkingDisabledOverrides()), "sk-test", 5)
			if err != nil {
				t.Fatalf("ProbeEndpoint error: %v", err)
			}
			if len(items) != 1 || !items[0].Success {
				t.Fatalf("端点拒绝关闭思考写法时探活仍应通过（回退为不发思考参数），got %+v", items)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(bodies) != 2 {
				t.Fatalf("应先按配置发一次、被拒后再发一次不带思考参数的请求，实际请求数 %d", len(bodies))
			}
			if _, ok := bodies[1]["thinking"]; ok {
				t.Fatalf("回退请求必须完全不带思考控制字段，got %+v", bodies[1])
			}
		})
	}
}

// 回退成功时必须如实报出「端点拒绝了已配置的关闭写法」以及最终发出的形态，
// 否则配置错误会被一次通过的探活静默掩盖。
func TestProbeEndpointReportsRejectedDialectOnFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, ok := body["thinking"]; ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"claude-opus-5-5 requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort"}}`))
			return
		}
		anthropicOK(w)
	}))
	defer srv.Close()

	items, err := tv.ProbeEndpoint(context.Background(), anthropicTarget(srv.URL, thinkingDisabledOverrides()), "sk-test", 5)
	if err != nil {
		t.Fatalf("ProbeEndpoint error: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %+v", items)
	}
	if items[0].ThinkingMode != "omitted" {
		t.Fatalf("回退后应报 thinking_mode=omitted，got %q", items[0].ThinkingMode)
	}
	if !strings.Contains(items[0].ThinkingRejected, "requires adaptive thinking") {
		t.Fatalf("应保留被拒方言的原始报错，got %q", items[0].ThinkingRejected)
	}
}

// 未发生回退时也要说清实际发出的形态：按配置发了就是 configured_disabled，
// 端点本来就没配思考控制字段就是 omitted；两种情况都不该带被拒报错。
func TestProbeEndpointReportsThinkingModeWithoutFallback(t *testing.T) {
	cases := []struct {
		name     string
		disabled map[string]any
		wantMode string
	}{
		{"按配置发送", thinkingDisabledOverrides(), "configured_disabled"},
		{"未配置思考控制字段", nil, "omitted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				anthropicOK(w)
			}))
			defer srv.Close()

			items, err := tv.ProbeEndpoint(context.Background(), anthropicTarget(srv.URL, tc.disabled), "sk-test", 5)
			if err != nil {
				t.Fatalf("ProbeEndpoint error: %v", err)
			}
			if len(items) != 1 || !items[0].Success {
				t.Fatalf("探活应通过，got %+v", items)
			}
			if items[0].ThinkingMode != tc.wantMode {
				t.Fatalf("thinking_mode = %q, want %q", items[0].ThinkingMode, tc.wantMode)
			}
			if items[0].ThinkingRejected != "" {
				t.Fatalf("未发生回退时不应带被拒报错，got %q", items[0].ThinkingRejected)
			}
		})
	}
}

// 鉴权 / 模型不存在 / 限流 / 服务端故障都不是「方言被拒」，回退只会把一次
// 真实故障变成两次请求；未配置任何思考控制字段时 400 也与方言无关。
func TestProbeEndpointDoesNotRetryWithoutThinking(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		disabled map[string]any
	}{
		{"鉴权失败", http.StatusUnauthorized, thinkingDisabledOverrides()},
		{"模型不存在", http.StatusNotFound, thinkingDisabledOverrides()},
		{"限流", http.StatusTooManyRequests, thinkingDisabledOverrides()},
		{"服务端故障", http.StatusInternalServerError, thinkingDisabledOverrides()},
		{"未配置思考控制字段", http.StatusBadRequest, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := 0

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				calls++
				mu.Unlock()
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":{"message":"nope"}}`))
			}))
			defer srv.Close()

			items, err := tv.ProbeEndpoint(context.Background(), anthropicTarget(srv.URL, tc.disabled), "sk-test", 5)
			if err != nil {
				t.Fatalf("ProbeEndpoint error: %v", err)
			}
			if len(items) != 1 || items[0].Success {
				t.Fatalf("探活应保持失败，got %+v", items)
			}
			mu.Lock()
			defer mu.Unlock()
			if calls != 1 {
				t.Fatalf("非方言被拒时不应回退重试，实际请求数 %d", calls)
			}
		})
	}
}

// 端点接受已配置的关闭写法时行为不变：只发一次、探活通过。
func TestProbeEndpointKeepsSingleRequestWhenDialectAccepted(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	sawThinking := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		calls++
		_, sawThinking = body["thinking"]
		mu.Unlock()
		anthropicOK(w)
	}))
	defer srv.Close()

	items, err := tv.ProbeEndpoint(context.Background(), anthropicTarget(srv.URL, thinkingDisabledOverrides()), "sk-test", 5)
	if err != nil {
		t.Fatalf("ProbeEndpoint error: %v", err)
	}
	if len(items) != 1 || !items[0].Success {
		t.Fatalf("探活应通过，got %+v", items)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 || !sawThinking {
		t.Fatalf("方言被接受时应只按配置发一次（calls=%d sawThinking=%v）", calls, sawThinking)
	}
}
