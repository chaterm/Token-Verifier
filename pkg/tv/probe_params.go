package tv

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/chaterm/token-verifier/internal/adapter"
	"github.com/chaterm/token-verifier/internal/config"
	"github.com/chaterm/token-verifier/internal/transport"
)

const (
	maxParamProbeTotalCases        = 24
	maxParamProbeCustomCases       = 8
	maxParamProbeEffortCandidates  = 8
	maxParamProbeExtraTemperatures = 6
	maxParamProbeTimeoutSec        = 600
	paramProbeTempPrompt           = "Reply with ok."
	paramProbeThinkingPrompt       = "What is 17 * 23? Answer with the final number only."
)

// ParamProbeCustomCase 自定义参数兼容探测用例（用于验证特定温度或 body_overrides 假设）。
type ParamProbeCustomCase struct {
	Label         string         `json:"label"`
	Temperature   *float64       `json:"temperature,omitempty"`
	BodyOverrides map[string]any `json:"body_overrides,omitempty"`
	Stream        *bool          `json:"stream,omitempty"`
	MaxTokens     *int           `json:"max_tokens,omitempty"`
	Prompt        string         `json:"prompt,omitempty"`
}

// ParamProbeOptions 端点参数兼容性轻量探测选项（零值即开启全部默认探测项）。
type ParamProbeOptions struct {
	ProtocolID             string                 `json:"protocol_id,omitempty"`
	TimeoutSec             int                    `json:"timeout_sec,omitempty"`
	IncludeTemperature     *bool                  `json:"include_temperature,omitempty"`
	ExtraTemperatures      []float64              `json:"extra_temperatures,omitempty"`
	IncludeConfigured      *bool                  `json:"include_configured,omitempty"`
	IncludeThinkingDisable *bool                  `json:"include_thinking_disable,omitempty"`
	EffortCandidates       *[]string              `json:"effort_candidates,omitempty"`
	FixedTemperature       *float64               `json:"fixed_temperature,omitempty"`
	CustomCases            []ParamProbeCustomCase `json:"custom_cases,omitempty"`
}

// ParamProbeCaseResult 单条参数兼容探测用例的实测结果。
type ParamProbeCaseResult struct {
	Category         string         `json:"category"`
	Label            string         `json:"label"`
	Protocol         string         `json:"protocol"`
	TransportMode    string         `json:"transport_mode"`
	SentTemperature  *float64       `json:"sent_temperature,omitempty"`
	SentOverrides    map[string]any `json:"sent_overrides,omitempty"`
	Success          bool           `json:"success"`
	HTTPCode         int            `json:"http_code"`
	ErrorKind        string         `json:"error_kind,omitempty"`
	ErrorMessage     string         `json:"error_message,omitempty"`
	LatencyMs        int            `json:"latency_ms"`
	ContentPreview   string         `json:"content_preview,omitempty"`
	ReasoningPreview string         `json:"reasoning_preview,omitempty"`
	PromptTokens     int            `json:"prompt_tokens"`
	CompletionTokens int            `json:"completion_tokens"`
	ReasoningTokens  int            `json:"reasoning_tokens"`
	ReasoningChars   int            `json:"reasoning_chars"`
}

// ParamProbeRejection 单项参数被网关拒绝的摘要。
type ParamProbeRejection struct {
	Value    string `json:"value"`
	HTTPCode int    `json:"http_code"`
	Error    string `json:"error"`
}

// ParamProbeEffortResult 被网关接受的单个思考档位实测观测。
type ParamProbeEffortResult struct {
	Value           string `json:"value"`
	ReasoningTokens int    `json:"reasoning_tokens"`
	ReasoningChars  int    `json:"reasoning_chars"`
	LatencyMs       int    `json:"latency_ms"`
}

// ParamProbeConfiguredEffort 当前端点已配置 effort_map 档位的实测结果。
type ParamProbeConfiguredEffort struct {
	MappedValue     any    `json:"mapped_value,omitempty"`
	OK              bool   `json:"ok"`
	HTTPCode        int    `json:"http_code"`
	ReasoningTokens int    `json:"reasoning_tokens"`
	ReasoningChars  int    `json:"reasoning_chars"`
	Error           string `json:"error,omitempty"`
}

// ParamProbeDialectResult 单个思考方言（主块或备选）的实测结论。
// Index = -1 表示主块 thinking；>=0 表示 thinking_alternatives 的下标。
// 调用方据此裁决：挑第一个有档位被接受的方言提升为主块。
type ParamProbeDialectResult struct {
	Index           int                   `json:"index"`
	AcceptedEfforts []string              `json:"accepted_efforts"`
	Rejected        []ParamProbeRejection `json:"rejected"`
	DisabledOK      *bool                 `json:"disabled_ok,omitempty"`
	// DisabledEffective 该方言的 disabled 块是否真正抑制了思考（成功且无思考）。
	DisabledEffective *bool  `json:"disabled_effective,omitempty"`
	DisabledReason    string `json:"disabled_error,omitempty"`
	// Block 该方言实际试过的思考块。回写方据此把命中的备选提升为主块 ——
	// 备选可能只是探针运行时按需补的（端点库里没有），不带块就无处可取。
	Block *config.ThinkingBlock `json:"block,omitempty"`
}

// ParamProbeTemperatureSummary 温度兼容性汇总。
type ParamProbeTemperatureSummary struct {
	OmittedOK *bool                 `json:"omitted_ok,omitempty"`
	Accepted  []float64             `json:"accepted"`
	Rejected  []ParamProbeRejection `json:"rejected"`
}

// ParamProbeThinkingSummary 思考开关与档位兼容性汇总。
type ParamProbeThinkingSummary struct {
	EffectiveTemperature       *float64                 `json:"effective_temperature,omitempty"`
	DefaultProducesReasoning   *bool                    `json:"default_produces_reasoning,omitempty"`
	DisableAccepted            []string                 `json:"disable_accepted"`
	DisableEffective           []string                 `json:"disable_effective"`
	DisableRejected            []ParamProbeRejection    `json:"disable_rejected"`
	EffortAccepted             []ParamProbeEffortResult `json:"effort_accepted"`
	EffortRejected             []ParamProbeRejection    `json:"effort_rejected"`
	ConfiguredDisabledOK       *bool                    `json:"configured_disabled_ok,omitempty"`
	ConfiguredDisabledReasonTk int                      `json:"configured_disabled_reasoning_tokens,omitempty"`
	// ConfiguredDisabledEffective 已配 disabled 块是否**真正**抑制了思考。
	// 请求成功（ConfiguredDisabledOK）不等于关掉了思考：常开思考的模型对
	// disabled 块照样返回 200 并照常思考，只有这个字段能区分。
	ConfiguredDisabledEffective *bool                                 `json:"configured_disabled_effective,omitempty"`
	ConfiguredEfforts           map[string]ParamProbeConfiguredEffort `json:"configured_efforts,omitempty"`
	// OmitEffective 真 omit（请求体完全不带任何思考参数）是否成功且确实无思考。
	// 单独成字段而非混进 DisableAccepted/Effective：omit 是「不发参数」而非某个
	// 具体关闭字段，语义不同，也不应挤掉更明确的关闭方式（保持 DisableEffective[0]
	// 指向最具体的关闭字段）。
	OmitEffective *bool `json:"omit_effective,omitempty"`
	// Dialects 逐方言结论（主块 + 实际试过的备选）。备选只在主块无任何档位
	// 被接受时才试，因此本列表不一定覆盖全部 thinking_alternatives。
	Dialects []ParamProbeDialectResult `json:"dialects,omitempty"`
}

// ParamProbeResult 端点参数兼容性实测总报告。
type ParamProbeResult struct {
	Protocol              string                       `json:"protocol"`
	TransportMode         string                       `json:"transport_mode"`
	Model                 string                       `json:"model"`
	TemperatureSummary    ParamProbeTemperatureSummary `json:"temperature_summary"`
	ThinkingSummary       ParamProbeThinkingSummary    `json:"thinking_summary"`
	Cases                 []ParamProbeCaseResult       `json:"cases"`
	TotalRequests         int                          `json:"total_requests"`
	TotalPromptTokens     int                          `json:"total_prompt_tokens"`
	TotalCompletionTokens int                          `json:"total_completion_tokens"`
	TotalReasoningTokens  int                          `json:"total_reasoning_tokens"`
	DurationMs            int                          `json:"duration_ms"`
	Truncated             bool                         `json:"truncated,omitempty"`
	ProbedAt              time.Time                    `json:"probed_at"`
}

type paramProbePlanCase struct {
	category    string
	label       string
	valueTag    string
	mappedValue any
	prompt      string
	maxTokens   int
	temperature *float64
	overrides   map[string]any
	stream      bool
	// dialect 所属思考方言：-1 = 主块 thinking；>=0 = thinking_alternatives 下标。
	dialect int
	// block 该用例所属方言的思考块（回写方据此提升命中的备选）。
	block *config.ThinkingBlock
}

// ProbeEndpointParams 对端点执行轻量参数兼容性探测（温度省略/0/1/自定义、当前思考配置、
// 思考关闭方式是否真正抑制 reasoning、各 effort 档位接受度与思考量），不修改调用方 target。
func ProbeEndpointParams(
	ctx context.Context,
	target TargetConfig,
	apiKey string,
	opts ParamProbeOptions,
) (*ParamProbeResult, error) {
	start := time.Now()
	proto, ad, mode, err := selectProbeProtocol(target, opts.ProtocolID)
	if err != nil {
		return nil, err
	}

	// 单请求超时跟随被测端点：调用方（TV-Watch）缺省会传端点自身 runtime.timeout_sec
	// （慢端点可达数百秒），上限仅防御离谱值，避免轻量探测被慢模型误判 timeout。
	timeoutSec := opts.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	if timeoutSec > maxParamProbeTimeoutSec {
		timeoutSec = maxParamProbeTimeoutSec
	}

	tempField := target.Request.TemperatureField
	if tempField == "" {
		tempField = "temperature"
	}

	// 剥离 request.body_overrides 中可能残留的 temperature_field，保证温度探测纯净隔离。
	baseOV := stripDotPath(cloneAnyMap(target.Request.BodyOverrides), tempField)

	includeTemp := opts.IncludeTemperature == nil || *opts.IncludeTemperature
	includeConfigured := opts.IncludeConfigured == nil || *opts.IncludeConfigured
	includeDisable := opts.IncludeThinkingDisable == nil || *opts.IncludeThinkingDisable

	client := transport.New(transport.Options{
		MaxConcurrency: 3,
		TimeoutSec:     timeoutSec,
		MaxAttempts:    1,
	})

	var allCases []ParamProbeCaseResult
	truncated := false
	budget := maxParamProbeTotalCases

	runBatch := func(planned []paramProbePlanCase) []ParamProbeCaseResult {
		if len(planned) == 0 || budget <= 0 {
			return nil
		}
		if len(planned) > budget {
			planned = planned[:budget]
			truncated = true
		}
		budget -= len(planned)

		tasks := make([]transport.Task, len(planned))
		for i, pc := range planned {
			mt := pc.maxTokens
			if mt <= 0 {
				mt = 64
			}
			// Anthropic 要求 max_tokens > thinking.budget_tokens，自动抬升防止误报 400。
			if proto.ID == "anthropic-messages" {
				if bt := extractAnthropicBudgetTokens(pc.overrides); bt > 0 && mt <= bt {
					mt = bt + 128
				}
			}
			tMode := "non_stream"
			if pc.stream {
				tMode = "stream"
			}
			tasks[i] = transport.Task{
				Adapter: ad,
				BaseURL: target.BaseURL,
				APIKey:  apiKey,
				Logical: adapter.LogicalRequest{
					Model:            target.Model,
					System:           "Reply concisely.",
					Prompt:           pc.prompt,
					MaxTokens:        &mt,
					Temperature:      pc.temperature,
					Stream:           pc.stream,
					Path:             proto.Path,
					TemperatureField: tempField,
				},
				Thinking:      adapter.ThinkingBlock{BodyOverrides: pc.overrides},
				TransportMode: tMode,
				RedactSecret:  apiKey,
			}
		}

		out := make([]ParamProbeCaseResult, len(planned))
		var mu sync.Mutex
		runner := transport.NewRunner(client)
		runner.Run(ctx, tasks, func(idx int, _ int, tr transport.Result) {
			pc := planned[idx]
			tMode := "non_stream"
			if pc.stream {
				tMode = "stream"
			}
			r := ParamProbeCaseResult{
				Category:         pc.category,
				Label:            pc.label,
				Protocol:         proto.ID,
				TransportMode:    tMode,
				SentTemperature:  pc.temperature,
				SentOverrides:    cloneAnyMap(pc.overrides),
				Success:          tr.ErrorKind == "",
				HTTPCode:         tr.HTTPCode,
				ErrorKind:        tr.ErrorKind,
				ErrorMessage:     tr.ErrorMsg,
				LatencyMs:        tr.LatencyMs,
				ContentPreview:   truncateRunes(tr.Response.Content, 160),
				ReasoningPreview: truncateRunes(tr.Response.ReasoningContent, 160),
				PromptTokens:     tr.Response.Usage.Prompt,
				CompletionTokens: tr.Response.Usage.Completion,
				ReasoningTokens:  tr.Response.Usage.Reasoning,
				ReasoningChars:   utf8.RuneCountInString(tr.Response.ReasoningContent),
			}
			mu.Lock()
			out[idx] = r
			mu.Unlock()
		})
		return out
	}

	tempSummary := ParamProbeTemperatureSummary{
		Accepted: []float64{},
		Rejected: []ParamProbeRejection{},
	}

	// 阶段 1：温度兼容性探测（独立隔离，不混入 thinking 参数）
	var tempPlanned []paramProbePlanCase
	if includeTemp {
		tempPlanned = append(tempPlanned, paramProbePlanCase{
			category:  "temperature",
			label:     "temp:omitted",
			valueTag:  "omitted",
			prompt:    paramProbeTempPrompt,
			maxTokens: 32,
			overrides: cloneAnyMap(baseOV),
			stream:    mode == "stream",
		})
		seenTemps := map[string]bool{}
		addTemp := func(v float64) {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 2 {
				return
			}
			key := strconv.FormatFloat(v, 'f', -1, 64)
			if seenTemps[key] {
				return
			}
			seenTemps[key] = true
			tvVal := v
			tempPlanned = append(tempPlanned, paramProbePlanCase{
				category:    "temperature",
				label:       "temp:" + key,
				valueTag:    key,
				prompt:      paramProbeTempPrompt,
				maxTokens:   32,
				temperature: &tvVal,
				overrides:   cloneAnyMap(baseOV),
				stream:      mode == "stream",
			})
		}
		addTemp(0.0)
		addTemp(1.0)
		extra := opts.ExtraTemperatures
		if len(extra) > maxParamProbeExtraTemperatures {
			extra = extra[:maxParamProbeExtraTemperatures]
		}
		for _, v := range extra {
			addTemp(v)
		}
	}

	tempResults := runBatch(tempPlanned)
	allCases = append(allCases, tempResults...)
	for i, r := range tempResults {
		if i >= len(tempPlanned) {
			break
		}
		pc := tempPlanned[i]
		if pc.temperature == nil {
			ok := r.Success
			tempSummary.OmittedOK = &ok
			if !r.Success {
				tempSummary.Rejected = append(tempSummary.Rejected, ParamProbeRejection{
					Value:    "omitted",
					HTTPCode: r.HTTPCode,
					Error:    r.ErrorMessage,
				})
			}
		} else if r.Success {
			tempSummary.Accepted = append(tempSummary.Accepted, *pc.temperature)
		} else {
			tempSummary.Rejected = append(tempSummary.Rejected, ParamProbeRejection{
				Value:    pc.valueTag,
				HTTPCode: r.HTTPCode,
				Error:    r.ErrorMessage,
			})
		}
	}

	// 决定阶段 2（思考开关/档位）使用的温度：优先用显式 FixedTemperature；
	// 否则若温度省略可用则不传温度；若网关强制要求显式温度，则自动回退到阶段 1 首个被接受的温度。
	var thinkingTemp *float64
	if opts.FixedTemperature != nil {
		v := *opts.FixedTemperature
		thinkingTemp = &v
	} else if tempSummary.OmittedOK != nil && !*tempSummary.OmittedOK && len(tempSummary.Accepted) > 0 {
		v := tempSummary.Accepted[0]
		for _, a := range tempSummary.Accepted {
			if a == 1.0 {
				v = a
				break
			}
		}
		thinkingTemp = &v
	}

	// 阶段 2：主块（已配思考块 + 关闭方式发现 + 显式 effort 候选 + 自定义用例）。
	// 备选方言（thinking_alternatives）只在主块没有任何档位被接受时才试 —— 先验
	// 猜对时不必为备选付请求代价，猜错时靠实测兜底。
	var stage2 []paramProbePlanCase

	if includeConfigured {
		planned, err := planConfiguredBlock(proto.Thinking, primaryDialect, "", baseOV, thinkingTemp, mode == "stream")
		if err != nil {
			return nil, err
		}
		stage2 = append(stage2, planned...)
	}

	if includeDisable {
		for _, dc := range defaultDisableCandidates(proto.ID, baseOV) {
			stage2 = append(stage2, paramProbePlanCase{
				category:    "thinking_disable",
				label:       dc.label,
				valueTag:    dc.tag,
				dialect:     primaryDialect,
				prompt:      paramProbeThinkingPrompt,
				maxTokens:   512,
				temperature: thinkingTemp,
				overrides:   dc.overrides,
				stream:      mode == "stream",
			})
		}
	}

	efforts := resolveEffortCandidates(proto.ID, opts.EffortCandidates)
	for _, eff := range efforts {
		ov := effortOverrideForProtocol(proto.ID, proto.Thinking, eff)
		if ov == nil {
			continue
		}
		stage2 = append(stage2, paramProbePlanCase{
			category:    "thinking_effort",
			label:       "effort:" + eff,
			valueTag:    eff,
			dialect:     primaryDialect,
			prompt:      paramProbeThinkingPrompt,
			maxTokens:   512,
			temperature: thinkingTemp,
			overrides:   adapter.DeepMerge(baseOV, ov),
			stream:      mode == "stream",
		})
	}

	custom := opts.CustomCases
	if len(custom) > maxParamProbeCustomCases {
		custom = custom[:maxParamProbeCustomCases]
		truncated = true
	}
	for i, cc := range custom {
		if err := checkCustomOverridesReserved(cc.BodyOverrides); err != nil {
			return nil, fmt.Errorf("custom_cases[%d]: %w", i, err)
		}
		lbl := strings.TrimSpace(cc.Label)
		if lbl == "" {
			lbl = fmt.Sprintf("custom:%d", i+1)
		}
		p := strings.TrimSpace(cc.Prompt)
		if p == "" {
			p = paramProbeThinkingPrompt
		}
		mt := 256
		if cc.MaxTokens != nil && *cc.MaxTokens > 0 {
			mt = *cc.MaxTokens
			if mt > 1024 {
				mt = 1024
			}
		}
		stFlag := mode == "stream"
		if cc.Stream != nil {
			stFlag = *cc.Stream
		}
		stage2 = append(stage2, paramProbePlanCase{
			category:    "custom",
			label:       lbl,
			valueTag:    lbl,
			dialect:     primaryDialect,
			prompt:      p,
			maxTokens:   mt,
			temperature: cc.Temperature,
			overrides:   adapter.DeepMerge(baseOV, cc.BodyOverrides),
			stream:      stFlag,
		})
	}

	stage2Results := runBatch(stage2)
	allCases = append(allCases, stage2Results...)

	thinkSummary := ParamProbeThinkingSummary{
		EffectiveTemperature: thinkingTemp,
		DisableAccepted:      []string{},
		DisableEffective:     []string{},
		DisableRejected:      []ParamProbeRejection{},
		EffortAccepted:       []ParamProbeEffortResult{},
		EffortRejected:       []ParamProbeRejection{},
	}
	dialectAcc := map[int]*ParamProbeDialectResult{}
	summarizeThinkingCases(stage2, stage2Results, &thinkSummary, dialectAcc)

	// 主块无任何档位被接受 → 逐个试备选方言（先验猜错时的实测兜底）。
	if len(proto.ThinkingAlternatives) > 0 && len(dialectResultOf(dialectAcc, primaryDialect).AcceptedEfforts) == 0 {
		var altCases []paramProbePlanCase
		for i, alt := range proto.ThinkingAlternatives {
			planned, err := planConfiguredBlock(alt, i, fmt.Sprintf("alt%d:", i), baseOV, thinkingTemp, mode == "stream")
			if err != nil {
				return nil, err
			}
			altCases = append(altCases, planned...)
		}
		altResults := runBatch(altCases)
		allCases = append(allCases, altResults...)
		summarizeThinkingCases(altCases, altResults, &thinkSummary, dialectAcc)
	}
	thinkSummary.Dialects = sortedDialectResults(dialectAcc)

	var totPrompt, totComp, totReason int
	for _, c := range allCases {
		totPrompt += c.PromptTokens
		totComp += c.CompletionTokens
		totReason += c.ReasoningTokens
	}

	return &ParamProbeResult{
		Protocol:              proto.ID,
		TransportMode:         mode,
		Model:                 target.Model,
		TemperatureSummary:    tempSummary,
		ThinkingSummary:       thinkSummary,
		Cases:                 allCases,
		TotalRequests:         len(allCases),
		TotalPromptTokens:     totPrompt,
		TotalCompletionTokens: totComp,
		TotalReasoningTokens:  totReason,
		DurationMs:            int(time.Since(start).Milliseconds()),
		Truncated:             truncated,
		ProbedAt:              time.Now().UTC(),
	}, nil
}

// primaryDialect 主块 thinking 的方言下标；thinking_alternatives 从 0 起编。
const primaryDialect = -1

// thinkingControlKeys 请求体里控制思考的字段名。真 omit（测模型默认行为）必须
// 把它们从全局 body_overrides 里剥掉，否则「不发参数」并不成立。
var thinkingControlKeys = []string{"thinking", "output_config", "reasoning", "reasoning_effort", "enable_thinking"}

// planConfiguredBlock 把一个思考方言块展开成实测用例：disabled 一次 +
// effort_map 的每个键一次（键排序保证确定性）。tagPrefix 给备选方言的 label
// 加前缀，避免与主块用例重名。
func planConfiguredBlock(
	blk config.ThinkingBlock,
	dialect int,
	tagPrefix string,
	baseOV map[string]any,
	temp *float64,
	stream bool,
) ([]paramProbePlanCase, error) {
	out := []paramProbePlanCase{{
		category:    "thinking_configured",
		label:       tagPrefix + "configured:disabled",
		valueTag:    "disabled",
		dialect:     dialect,
		block:       &blk,
		prompt:      paramProbeThinkingPrompt,
		maxTokens:   512,
		temperature: temp,
		overrides:   adapter.DeepMerge(baseOV, blk.Disabled.BodyOverrides),
		stream:      stream,
	}}
	if len(blk.Enabled.EffortMap) == 0 {
		return out, nil
	}
	keys := make([]string, 0, len(blk.Enabled.EffortMap))
	for k := range blk.Enabled.EffortMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		mapped := blk.Enabled.EffortMap[k]
		expanded, ok := adapter.ExpandPlaceholders(blk.Enabled.BodyOverrides, mapped).(map[string]any)
		if !ok {
			// 旧实现用 comma-ok 静默丢弃：断言失败时 thinking 块会被无声丢掉，
			// 用例退化成「只有全局 overrides」，实测结论完全失真却照常上报。
			return nil, fmt.Errorf("thinking 块 body_overrides 展开后不是 JSON 对象（effort=%q）", k)
		}
		out = append(out, paramProbePlanCase{
			category:    "thinking_configured",
			label:       tagPrefix + "configured:effort:" + k,
			valueTag:    k,
			mappedValue: mapped,
			dialect:     dialect,
			block:       &blk,
			prompt:      paramProbeThinkingPrompt,
			maxTokens:   512,
			temperature: temp,
			overrides:   adapter.DeepMerge(baseOV, expanded),
			stream:      stream,
		})
	}
	return out, nil
}

// dialectResultOf 取（或惰性创建）某方言的累计结论。
func dialectResultOf(acc map[int]*ParamProbeDialectResult, idx int) *ParamProbeDialectResult {
	if r, ok := acc[idx]; ok {
		return r
	}
	r := &ParamProbeDialectResult{
		Index:           idx,
		AcceptedEfforts: []string{},
		Rejected:        []ParamProbeRejection{},
	}
	acc[idx] = r
	return r
}

// sortedDialectResults 按方言下标升序输出（主块 -1 排最前），保证结果确定性。
func sortedDialectResults(acc map[int]*ParamProbeDialectResult) []ParamProbeDialectResult {
	if len(acc) == 0 {
		return nil
	}
	idxs := make([]int, 0, len(acc))
	for i := range acc {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	out := make([]ParamProbeDialectResult, 0, len(idxs))
	for _, i := range idxs {
		out = append(out, *acc[i])
	}
	return out
}

// summarizeThinkingCases 把一批思考用例的实测结果归入汇总与逐方言结论。
// 主块的已配档位额外写进 ConfiguredEfforts（保持既有消费方契约）。
func summarizeThinkingCases(
	planned []paramProbePlanCase,
	results []ParamProbeCaseResult,
	sum *ParamProbeThinkingSummary,
	acc map[int]*ParamProbeDialectResult,
) {
	for i, r := range results {
		if i >= len(planned) {
			break
		}
		pc := planned[i]
		hasReasoning := r.ReasoningTokens > 0 || r.ReasoningChars > 0
		switch pc.category {
		case "thinking_configured":
			d := dialectResultOf(acc, pc.dialect)
			if d.Block == nil {
				d.Block = pc.block
			}
			if pc.valueTag == "disabled" {
				ok := r.Success
				eff := r.Success && !hasReasoning
				d.DisabledOK = &ok
				d.DisabledEffective = &eff
				d.DisabledReason = r.ErrorMessage
				if pc.dialect == primaryDialect {
					sum.ConfiguredDisabledOK = &ok
					sum.ConfiguredDisabledEffective = &eff
					sum.ConfiguredDisabledReasonTk = r.ReasoningTokens
				}
				continue
			}
			if r.Success {
				d.AcceptedEfforts = append(d.AcceptedEfforts, pc.valueTag)
			} else {
				d.Rejected = append(d.Rejected, ParamProbeRejection{
					Value:    pc.valueTag,
					HTTPCode: r.HTTPCode,
					Error:    r.ErrorMessage,
				})
			}
			if pc.dialect == primaryDialect {
				if sum.ConfiguredEfforts == nil {
					sum.ConfiguredEfforts = map[string]ParamProbeConfiguredEffort{}
				}
				sum.ConfiguredEfforts[pc.valueTag] = ParamProbeConfiguredEffort{
					MappedValue:     pc.mappedValue,
					OK:              r.Success,
					HTTPCode:        r.HTTPCode,
					ReasoningTokens: r.ReasoningTokens,
					ReasoningChars:  r.ReasoningChars,
					Error:           r.ErrorMessage,
				}
			}
		case "thinking_disable":
			if pc.valueTag == "default_omit" {
				if r.Success {
					prod := hasReasoning
					sum.DefaultProducesReasoning = &prod
					eff := !hasReasoning
					sum.OmitEffective = &eff
				}
				continue
			}
			if r.Success {
				sum.DisableAccepted = append(sum.DisableAccepted, pc.valueTag)
				if !hasReasoning {
					sum.DisableEffective = append(sum.DisableEffective, pc.valueTag)
				}
			} else {
				sum.DisableRejected = append(sum.DisableRejected, ParamProbeRejection{
					Value:    pc.valueTag,
					HTTPCode: r.HTTPCode,
					Error:    r.ErrorMessage,
				})
			}
		case "thinking_effort":
			if r.Success {
				sum.EffortAccepted = append(sum.EffortAccepted, ParamProbeEffortResult{
					Value:           pc.valueTag,
					ReasoningTokens: r.ReasoningTokens,
					ReasoningChars:  r.ReasoningChars,
					LatencyMs:       r.LatencyMs,
				})
			} else {
				sum.EffortRejected = append(sum.EffortRejected, ParamProbeRejection{
					Value:    pc.valueTag,
					HTTPCode: r.HTTPCode,
					Error:    r.ErrorMessage,
				})
			}
		}
	}
}

type disableCandidate struct {
	label     string
	tag       string
	overrides map[string]any // 已是最终请求体注入（调用方不再与 baseOV 合并）
}

// defaultDisableCandidates 各协议的关闭思考候选。overrides 为最终注入：
// default_omit 是**真 omit**（从 baseOV 剥掉全部思考控制字段），其余候选与
// baseOV 深合并。
func defaultDisableCandidates(protocolID string, baseOV map[string]any) []disableCandidate {
	omit := stripKeys(baseOV, thinkingControlKeys...)
	switch protocolID {
	case "openai-chat":
		return []disableCandidate{
			{label: "disable:default_omit", tag: "default_omit", overrides: omit},
			{label: "disable:reasoning_effort=none", tag: "reasoning_effort=none", overrides: adapter.DeepMerge(baseOV, map[string]any{"reasoning_effort": "none"})},
			{label: "disable:thinking.type=disabled", tag: "thinking.type=disabled", overrides: adapter.DeepMerge(baseOV, map[string]any{"thinking": map[string]any{"type": "disabled"}})},
			{label: "disable:enable_thinking=false", tag: "enable_thinking=false", overrides: adapter.DeepMerge(baseOV, map[string]any{"enable_thinking": false})},
		}
	case "openai-responses":
		return []disableCandidate{
			{label: "disable:default_omit", tag: "default_omit", overrides: omit},
			{label: "disable:reasoning.effort=none", tag: "reasoning.effort=none", overrides: adapter.DeepMerge(baseOV, map[string]any{"reasoning": map[string]any{"effort": "none"}})},
		}
	case "anthropic-messages":
		return []disableCandidate{
			{label: "disable:default_omit", tag: "default_omit", overrides: omit},
			{label: "disable:thinking.type=disabled", tag: "thinking.type=disabled", overrides: adapter.DeepMerge(baseOV, map[string]any{"thinking": map[string]any{"type": "disabled"}})},
		}
	default:
		return nil
	}
}

// resolveEffortCandidates 档位发现候选。显式候选优先；否则只有 openai 两协议
// 有协议级默认档位 —— 其余协议的档位形态由端点自己配置的 thinking 块（含
// thinking_alternatives）承载，已由 planConfiguredBlock 覆盖，不再重复探测。
func resolveEffortCandidates(protocolID string, explicit *[]string) []string {
	var raw []string
	if explicit != nil {
		raw = *explicit
	} else if protocolID == "openai-chat" || protocolID == "openai-responses" {
		raw = []string{"low", "medium", "high", "max", "xhigh"}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		v := strings.TrimSpace(s)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if len(out) >= maxParamProbeEffortCandidates {
			break
		}
	}
	return out
}

// effortOverrideForProtocol 显式档位候选的请求体注入。openai 两协议有协议级
// 通用形态；其余协议**不含任何厂商专属分支** —— 直接用端点自己配置的 enabled
// 模板回放，方言知识因此只存在于预设一处。
func effortOverrideForProtocol(protocolID string, blk config.ThinkingBlock, effort string) map[string]any {
	switch protocolID {
	case "openai-chat":
		return map[string]any{"reasoning_effort": effort}
	case "openai-responses":
		return map[string]any{"reasoning": map[string]any{"effort": effort, "summary": "auto"}}
	}
	if len(blk.Enabled.BodyOverrides) == 0 {
		return nil
	}
	expanded, ok := adapter.ExpandPlaceholders(blk.Enabled.BodyOverrides, effort).(map[string]any)
	if !ok || len(expanded) == 0 {
		return nil
	}
	return expanded
}

func selectProbeProtocol(target TargetConfig, protocolID string) (ProtocolConfig, adapter.Adapter, string, error) {
	var chosen *ProtocolConfig
	if strings.TrimSpace(protocolID) != "" {
		for i := range target.Protocols {
			if target.Protocols[i].ID == protocolID {
				chosen = &target.Protocols[i]
				break
			}
		}
		if chosen == nil {
			return ProtocolConfig{}, nil, "", fmt.Errorf("端点未配置指定协议 %q", protocolID)
		}
	} else {
		for i := range target.Protocols {
			if target.Protocols[i].Weight > 0 {
				chosen = &target.Protocols[i]
				break
			}
		}
		if chosen == nil {
			return ProtocolConfig{}, nil, "", fmt.Errorf("未配置任何 weight > 0 的协议")
		}
	}
	ad, ok := adapter.Get(chosen.ID)
	if !ok {
		return ProtocolConfig{}, nil, "", fmt.Errorf("未知协议适配器: %s", chosen.ID)
	}
	mode := "non_stream"
	if chosen.Transport.Stream > 0 && chosen.Capabilities.Stream {
		mode = "stream"
	}
	return *chosen, ad, mode, nil
}

func checkCustomOverridesReserved(ov map[string]any) error {
	for k := range ov {
		if config.ReservedFields[k] {
			return fmt.Errorf("body_overrides 不允许设置保留字段 %q", k)
		}
	}
	return nil
}

func cloneAnyMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneAnyVal(v)
	}
	return out
}

func cloneAnyVal(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return cloneAnyMap(t)
	case []any:
		cp := make([]any, len(t))
		for i, x := range t {
			cp[i] = cloneAnyVal(x)
		}
		return cp
	default:
		return v
	}
}

func stripDotPath(m map[string]any, dotPath string) map[string]any {
	if len(m) == 0 || strings.TrimSpace(dotPath) == "" {
		return m
	}
	segs := strings.Split(dotPath, ".")
	cur := m
	for i := 0; i < len(segs)-1; i++ {
		next, ok := cur[segs[i]].(map[string]any)
		if !ok {
			return m
		}
		cur = next
	}
	delete(cur, segs[len(segs)-1])
	return m
}

// stripKeys 返回剔除了指定顶层键的副本（不改入参）。用于构造「真 omit」请求体：
// 全局 body_overrides 里若残留思考控制字段，不剥掉就不算 omit。
func stripKeys(m map[string]any, keys ...string) map[string]any {
	out := cloneAnyMap(m)
	if out == nil {
		out = map[string]any{}
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// extractAnthropicBudgetTokens 读取 thinking.budget_tokens。覆盖 YAML/JSON/
// 手工配置可能产生的全部数值形态 —— 漏掉任何一种都会让 max_tokens 抬升安全阀
// 静默失效，把「配置写错」误报成网关 400。
func extractAnthropicBudgetTokens(ov map[string]any) int {
	th, ok := ov["thinking"].(map[string]any)
	if !ok {
		return 0
	}
	switch v := th["budget_tokens"].(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	case uint:
		return int(v)
	case float32:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
		if f, err := v.Float64(); err == nil {
			return int(f)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return 0
}
