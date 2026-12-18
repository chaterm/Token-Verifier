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

func TestProbeEndpointOmitsTemperatureForFixedTempModels(t *testing.T) {
	var sawTempKey bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, ok := body["temperature"]; ok {
			sawTempKey = true
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid temperature: only 0.6 is allowed for this model"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "Hello TV-Watch"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 4},
		})
	}))
	defer srv.Close()

	target := tv.TargetConfig{
		BaseURL: srv.URL,
		Model:   "kimi-k3.1-pro",
		Protocols: []tv.ProtocolConfig{{
			ID:           "openai-chat",
			Weight:       1,
			Capabilities: tv.Capabilities{Stream: true, Tools: true, Thinking: true, Present: true},
			Transport:    tv.TransportMix{NonStream: 1.0},
		}},
	}
	items, err := tv.ProbeEndpoint(context.Background(), target, "sk-kimi-test", 5)
	if err != nil {
		t.Fatalf("ProbeEndpoint error: %v", err)
	}
	if sawTempKey {
		t.Fatalf("ProbeEndpoint should omit temperature by default so fixed-temp models pass connectivity check")
	}
	if len(items) != 1 || !items[0].Success {
		t.Fatalf("expected ProbeEndpoint success, got %+v", items)
	}
}

func TestProbeEndpointParamsKimiLikeGateway(t *testing.T) {
	// 模拟类似 Kimi K3.1 Pro 的网关行为：
	// - temperature 只允许省略或 0.6；传 0 或 1 报 400
	// - reasoning_effort 只接受 low/high/max（不接受 none / medium / xhigh）
	// - thinking.type=disabled 与 enable_thinking=false 返回 200 但静默忽略（始终产生 reasoning_tokens）
	var mu sync.Mutex
	seenBodies := []map[string]any{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		seenBodies = append(seenBodies, body)
		mu.Unlock()

		if rawTemp, hasTemp := body["temperature"]; hasTemp {
			if f, ok := rawTemp.(float64); !ok || f != 0.6 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid temperature: only 0.6 is allowed for this model"}}`))
				return
			}
		}

		reasoningTokens := 90
		if eff, ok := body["reasoning_effort"].(string); ok {
			switch eff {
			case "low":
				reasoningTokens = 40
			case "high":
				reasoningTokens = 160
			case "max":
				reasoningTokens = 320
			default:
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"unsupported reasoning_effort: ` + eff + `"}}`))
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"content":           "391",
						"reasoning_content": "17*23=391",
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     20,
				"completion_tokens": 10 + reasoningTokens,
				"completion_tokens_details": map[string]any{
					"reasoning_tokens": reasoningTokens,
				},
			},
		})
	}))
	defer srv.Close()

	target := tv.TargetConfig{
		BaseURL: srv.URL,
		Model:   "kimi-k3.1-pro",
		Request: tv.RequestConfig{
			TemperatureField: "temperature",
			// 刻意放一个旧 temperature override，确认 ProbeEndpointParams 会隔离剥离它
			BodyOverrides: map[string]any{"temperature": 0.6, "user": "probe"},
		},
		Protocols: []tv.ProtocolConfig{{
			ID:           "openai-chat",
			Weight:       1,
			Capabilities: tv.Capabilities{Stream: false, Tools: true, Thinking: true, Present: true},
			Transport:    tv.TransportMix{NonStream: 1.0},
			Thinking: tv.ThinkingBlock{
				Disabled: tv.ThinkingMode{BodyOverrides: map[string]any{"reasoning_effort": "none"}},
				Enabled: tv.ThinkingMode{
					EffortMap:     map[string]any{"low": "low", "medium": "high", "high": "max"},
					BodyOverrides: map[string]any{"reasoning_effort": "${thinking_effort}"},
				},
			},
		}},
	}

	res, err := tv.ProbeEndpointParams(context.Background(), target, "sk-kimi-secret", tv.ParamProbeOptions{
		ExtraTemperatures: []float64{0.6},
	})
	if err != nil {
		t.Fatalf("ProbeEndpointParams failed: %v", err)
	}

	// 不得原地污染 target.Request.BodyOverrides
	if target.Request.BodyOverrides["temperature"] != 0.6 {
		t.Fatalf("caller target.Request.BodyOverrides mutated: %+v", target.Request.BodyOverrides)
	}

	if res.TemperatureSummary.OmittedOK == nil || !*res.TemperatureSummary.OmittedOK {
		t.Errorf("expected omitted temperature OK, got %+v", res.TemperatureSummary)
	}
	if len(res.TemperatureSummary.Accepted) != 1 || res.TemperatureSummary.Accepted[0] != 0.6 {
		t.Errorf("expected only 0.6 accepted, got %+v", res.TemperatureSummary.Accepted)
	}
	if len(res.TemperatureSummary.Rejected) != 2 {
		t.Errorf("expected 0 and 1 rejected, got %+v", res.TemperatureSummary.Rejected)
	}

	// 默认即产出 reasoning，且没有任何关闭方式真正把 reasoning 降为 0（always-on）
	if res.ThinkingSummary.DefaultProducesReasoning == nil || !*res.ThinkingSummary.DefaultProducesReasoning {
		t.Errorf("expected default_produces_reasoning=true, got %+v", res.ThinkingSummary)
	}
	if len(res.ThinkingSummary.DisableEffective) != 0 {
		t.Errorf("expected no effective disable method for always-on model, got %+v", res.ThinkingSummary.DisableEffective)
	}
	if len(res.ThinkingSummary.DisableAccepted) != 2 {
		t.Errorf("expected thinking.type=disabled & enable_thinking=false accepted (200), got %+v", res.ThinkingSummary.DisableAccepted)
	}
	if res.ThinkingSummary.ConfiguredDisabledOK == nil || *res.ThinkingSummary.ConfiguredDisabledOK {
		t.Errorf("expected configured:disabled (reasoning_effort=none) rejected, got %+v", res.ThinkingSummary.ConfiguredDisabledOK)
	}

	// effort 接受 low/high/max，拒绝 medium/xhigh
	if len(res.ThinkingSummary.EffortAccepted) != 3 {
		t.Errorf("expected 3 accepted efforts (low/high/max), got %+v", res.ThinkingSummary.EffortAccepted)
	}
	if len(res.ThinkingSummary.EffortRejected) != 2 {
		t.Errorf("expected 2 rejected efforts (medium/xhigh), got %+v", res.ThinkingSummary.EffortRejected)
	}
	for _, eff := range res.ThinkingSummary.EffortAccepted {
		if eff.Value == "max" && eff.ReasoningTokens != 320 {
			t.Errorf("expected max reasoning_tokens=320, got %d", eff.ReasoningTokens)
		}
	}

	// 校验自定义保留字段拦截
	_, err = tv.ProbeEndpointParams(context.Background(), target, "sk-kimi-secret", tv.ParamProbeOptions{
		CustomCases: []tv.ParamProbeCustomCase{
			{Label: "bad", BodyOverrides: map[string]any{"model": "hack"}},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "保留字段") {
		t.Errorf("expected reserved field rejection, got %v", err)
	}
}

func TestProbeEndpointParamsEffectiveDisableAndAutoTempFallback(t *testing.T) {
	// 模拟要求必须显式传 temperature=0.6 且支持 enable_thinking=false 真正关闭思考的网关
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)

		rawTemp, hasTemp := body["temperature"]
		if !hasTemp || rawTemp != 0.6 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"temperature 0.6 is required"}}`))
			return
		}
		reasoningTokens := 120
		if et, ok := body["enable_thinking"].(bool); ok && !et {
			reasoningTokens = 0
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": "391"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{
				"prompt_tokens":     15,
				"completion_tokens": 5 + reasoningTokens,
				"completion_tokens_details": map[string]any{
					"reasoning_tokens": reasoningTokens,
				},
			},
		})
	}))
	defer srv.Close()

	target := tv.TargetConfig{
		BaseURL: srv.URL,
		Model:   "strict-qwen",
		Protocols: []tv.ProtocolConfig{{
			ID:           "openai-chat",
			Weight:       1,
			Capabilities: tv.Capabilities{Stream: false, Tools: true, Thinking: true, Present: true},
			Transport:    tv.TransportMix{NonStream: 1.0},
		}},
	}

	emptyEfforts := []string{}
	includeCfg := false
	res, err := tv.ProbeEndpointParams(context.Background(), target, "sk-test", tv.ParamProbeOptions{
		ExtraTemperatures: []float64{0.6},
		IncludeConfigured: &includeCfg,
		EffortCandidates:  &emptyEfforts,
	})
	if err != nil {
		t.Fatalf("ProbeEndpointParams failed: %v", err)
	}
	if res.TemperatureSummary.OmittedOK == nil || *res.TemperatureSummary.OmittedOK {
		t.Fatalf("expected omitted temp rejected")
	}
	if res.ThinkingSummary.EffectiveTemperature == nil || *res.ThinkingSummary.EffectiveTemperature != 0.6 {
		t.Fatalf("expected thinking stage to auto-fallback to 0.6, got %+v", res.ThinkingSummary.EffectiveTemperature)
	}
	if len(res.ThinkingSummary.DisableEffective) != 1 || res.ThinkingSummary.DisableEffective[0] != "enable_thinking=false" {
		t.Fatalf("expected enable_thinking=false effective, got %+v", res.ThinkingSummary.DisableEffective)
	}
}

// anthropicAdaptiveGateway 模拟 Claude 5.5 风格网关：
//   - thinking.type=enabled（budget_tokens）与 thinking.type=disabled 一律 400
//   - thinking.type=adaptive + output_config.effort 接受，effort 越高思考越长
//   - 完全不发 thinking 参数（omit）时走模型默认，仍产出思考（常开思考）
func anthropicAdaptiveGateway(t *testing.T) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	seen := []map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, body)
		mu.Unlock()

		th, _ := body["thinking"].(map[string]any)
		switch th["type"] {
		case "enabled", "disabled":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort"}}`))
			return
		}

		thinking := "17*23=391"
		if oc, ok := body["output_config"].(map[string]any); ok {
			switch oc["effort"] {
			case "low":
				thinking = "391"
			case "high":
				thinking = "先拆解 17*23，再逐步相乘并交叉校验，得到 391"
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]any{
				{"type": "thinking", "thinking": thinking},
				{"type": "text", "text": "391"},
			},
			"usage": map[string]any{"input_tokens": 20, "output_tokens": 12},
		})
	}))
	return srv, &seen
}

func anthropicDialectTarget(baseURL string) tv.TargetConfig {
	return tv.TargetConfig{
		BaseURL: baseURL,
		Model:   "claude-opus-5-5",
		Request: tv.RequestConfig{TemperatureField: "temperature"},
		Protocols: []tv.ProtocolConfig{{
			ID:           "anthropic-messages",
			Weight:       1,
			Capabilities: tv.Capabilities{Stream: false, Tools: true, Thinking: true, Temperature: true, Present: true},
			Transport:    tv.TransportMix{NonStream: 1.0},
			// 主块故意放旧方言（先验猜错），备选放 adaptive。
			Thinking: tv.ThinkingBlock{
				Disabled: tv.ThinkingMode{BodyOverrides: map[string]any{}},
				Enabled: tv.ThinkingMode{
					EffortMap:     map[string]any{"low": 1024, "medium": 4096, "high": 16384},
					BodyOverrides: map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": "${thinking_effort}"}},
				},
			},
			ThinkingAlternatives: []tv.ThinkingBlock{{
				Disabled: tv.ThinkingMode{BodyOverrides: map[string]any{}},
				Enabled: tv.ThinkingMode{
					EffortMap: map[string]any{"low": "low", "medium": "medium", "high": "high"},
					BodyOverrides: map[string]any{
						"thinking":      map[string]any{"type": "adaptive"},
						"output_config": map[string]any{"effort": "${thinking_effort}"},
					},
				},
			}},
		}},
	}
}

func TestProbeEndpointParamsAnthropicDialectFallback(t *testing.T) {
	srv, _ := anthropicAdaptiveGateway(t)
	defer srv.Close()

	res, err := tv.ProbeEndpointParams(context.Background(), anthropicDialectTarget(srv.URL), "sk-test", tv.ParamProbeOptions{})
	if err != nil {
		t.Fatalf("ProbeEndpointParams failed: %v", err)
	}

	byIndex := map[int]tv.ParamProbeDialectResult{}
	for _, d := range res.ThinkingSummary.Dialects {
		byIndex[d.Index] = d
	}
	primary, ok := byIndex[-1]
	if !ok {
		t.Fatalf("缺少主块方言结论: %+v", res.ThinkingSummary.Dialects)
	}
	if len(primary.AcceptedEfforts) != 0 {
		t.Errorf("主块（budget_tokens 形态）应全部被拒, got %+v", primary.AcceptedEfforts)
	}
	if len(primary.Rejected) != 3 {
		t.Errorf("主块应有 3 个档位被拒, got %+v", primary.Rejected)
	}
	alt, ok := byIndex[0]
	if !ok {
		t.Fatalf("主块全拒后应回放备选方言: %+v", res.ThinkingSummary.Dialects)
	}
	if len(alt.AcceptedEfforts) != 3 {
		t.Errorf("备选（adaptive 形态）应 3 档全接受, got %+v (rejected=%+v)", alt.AcceptedEfforts, alt.Rejected)
	}
	// 回写方靠 Block 把命中的备选提升为主块（备选可能只是探针运行时按需补的，
	// 端点库里没有），不带块就无处可取。
	if alt.Block == nil {
		t.Fatalf("备选方言结论必须携带实际试过的思考块")
	}
	if got := alt.Block.Enabled.BodyOverrides["thinking"].(map[string]any)["type"]; got != "adaptive" {
		t.Errorf("备选块应是 adaptive 形态, got %v", got)
	}

	// 常开思考：omit 成功但仍产出思考，thinking.type=disabled 被 400。
	if res.ThinkingSummary.DefaultProducesReasoning == nil || !*res.ThinkingSummary.DefaultProducesReasoning {
		t.Errorf("expected default_produces_reasoning=true, got %+v", res.ThinkingSummary)
	}
	if res.ThinkingSummary.OmitEffective == nil || *res.ThinkingSummary.OmitEffective {
		t.Errorf("常开思考模型的 omit 不应算有效关闭, got %+v", res.ThinkingSummary.OmitEffective)
	}
	if res.ThinkingSummary.ConfiguredDisabledEffective == nil || *res.ThinkingSummary.ConfiguredDisabledEffective {
		t.Errorf("已配 disabled 块（omit）不应算真正抑制思考, got %+v", res.ThinkingSummary.ConfiguredDisabledEffective)
	}
	foundDisabledRejected := false
	for _, r := range res.ThinkingSummary.DisableRejected {
		if r.Value == "thinking.type=disabled" {
			foundDisabledRejected = true
		}
	}
	if !foundDisabledRejected {
		t.Errorf("thinking.type=disabled 应被 400 拒绝, got %+v", res.ThinkingSummary.DisableRejected)
	}
}

// 主块有档位被接受时不应浪费请求去试备选。
func TestProbeEndpointParamsSkipsAlternativesWhenPrimaryWorks(t *testing.T) {
	srv, _ := anthropicAdaptiveGateway(t)
	defer srv.Close()

	target := anthropicDialectTarget(srv.URL)
	// 把主块换成 adaptive，备选保持不变。
	target.Protocols[0].Thinking = target.Protocols[0].ThinkingAlternatives[0]

	res, err := tv.ProbeEndpointParams(context.Background(), target, "sk-test", tv.ParamProbeOptions{})
	if err != nil {
		t.Fatalf("ProbeEndpointParams failed: %v", err)
	}
	for _, d := range res.ThinkingSummary.Dialects {
		if d.Index != -1 {
			t.Fatalf("主块可用时不应试备选, got dialect %+v", d)
		}
	}
	if len(res.ThinkingSummary.Dialects[0].AcceptedEfforts) != 3 {
		t.Errorf("主块 adaptive 应 3 档全接受, got %+v", res.ThinkingSummary.Dialects[0])
	}
}

// 真 omit 必须把全局 body_overrides 里残留的思考控制字段也剥掉。
func TestProbeEndpointParamsTrueOmitStripsGlobalThinkingKeys(t *testing.T) {
	srv, _ := anthropicAdaptiveGateway(t)
	defer srv.Close()

	target := anthropicDialectTarget(srv.URL)
	target.Protocols[0].ThinkingAlternatives = nil
	target.Request.BodyOverrides = map[string]any{
		"thinking":         map[string]any{"type": "enabled", "budget_tokens": 8},
		"output_config":    map[string]any{"effort": "high"},
		"reasoning_effort": "high",
		"user":             "probe",
	}

	res, err := tv.ProbeEndpointParams(context.Background(), target, "sk-test", tv.ParamProbeOptions{
		IncludeTemperature: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("ProbeEndpointParams failed: %v", err)
	}

	var omitCase *tv.ParamProbeCaseResult
	for i := range res.Cases {
		if res.Cases[i].Label == "disable:default_omit" {
			omitCase = &res.Cases[i]
		}
	}
	if omitCase == nil {
		t.Fatalf("缺少 default_omit 用例: %+v", res.Cases)
	}
	for _, k := range []string{"thinking", "output_config", "reasoning_effort"} {
		if _, has := omitCase.SentOverrides[k]; has {
			t.Errorf("真 omit 不应残留 %q: %+v", k, omitCase.SentOverrides)
		}
	}
	if omitCase.SentOverrides["user"] != "probe" {
		t.Errorf("非思考字段应保留: %+v", omitCase.SentOverrides)
	}
}

func boolPtr(b bool) *bool { return &b }
