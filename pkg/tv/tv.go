// Package tv 为嵌入式上层平台（如 TV-Watch）提供统一的纯 Go SDK 接口。
//
// 所有采集、协议适配、统计检验、可比性闸门与证据读写原语均直接委托给内部实现，
// 保证上层平台与 tv CLI 的数据格式、plan_digest 与统计口径 100% 同源，绝不双写。
package tv

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/chaterm/token-verifier/internal/adapter"
	"github.com/chaterm/token-verifier/internal/collect"
	"github.com/chaterm/token-verifier/internal/compare"
	"github.com/chaterm/token-verifier/internal/config"
	"github.com/chaterm/token-verifier/internal/plan"
	"github.com/chaterm/token-verifier/internal/probe"
	"github.com/chaterm/token-verifier/internal/rawdata"
	"github.com/chaterm/token-verifier/internal/stats"
	"github.com/chaterm/token-verifier/internal/suite"
	"github.com/chaterm/token-verifier/internal/transport"
)

// —— 核心配置与题库类型导出 ——

type (
	ConfigFile          = config.File
	TargetConfig        = config.Target
	ProtocolConfig      = config.ProtocolConfig
	Capabilities        = config.Capabilities
	TransportMix        = config.TransportMix
	ThinkingBlock       = config.ThinkingBlock
	ThinkingMode        = config.ThinkingMode
	RequestConfig       = config.RequestConfig
	SuiteRef            = config.SuiteRef
	ProbeConfig         = config.ProbeConfig
	RuntimeConfig       = config.Runtime
	PaddingConfig       = config.Padding
	SuiteItemInfo       = config.SuiteItemInfo
	ProbeThresholds     = config.ProbeThresholds
	ResolvedThreshold   = config.ResolvedThreshold
	MissingThresholdErr = config.MissingThresholdError

	SuiteFile      = suite.File
	OutputContract = suite.OutputContract
	NormalizeSpace = suite.NormalizeSpace
	ProbeSet       = suite.ProbeSet
	SuiteTool      = suite.Tool
	SuiteItem      = suite.Item
	Normalizer     = suite.Normalizer

	CollectionPlan = plan.CollectionPlan
	ProbePlan      = plan.ProbePlan

	RawDataFile         = rawdata.File
	RawManifest         = rawdata.Manifest
	RawEndpoint         = rawdata.Endpoint
	RawSkip             = rawdata.Skip
	RawUsage            = rawdata.Usage
	RawRecord           = rawdata.Record
	RawCellAggregate    = rawdata.CellAggregate
	RawTransportMetrics = rawdata.TransportMetrics
	RawAggregates       = rawdata.Aggregates
	RawTransport        = rawdata.Transport
	RawCollectionPlan   = rawdata.CollectionPlan
	RawProbePlan        = rawdata.ProbePlan
	NumRandomItemSpec   = rawdata.NumRandomItemSpec

	Probe         = probe.Probe
	ProbeMeta     = probe.ProbeMeta
	StatKind      = probe.StatKind
	CellPair      = probe.CellPair
	Observation   = probe.Observation
	Verdict       = probe.Verdict
	BucketVerdict = probe.BucketVerdict
	CellDetail    = probe.CellDetail

	CompareResult           = compare.Result
	CompareOptions          = compare.Options
	CompareScope            = compare.Scope
	ScopeExclusion          = compare.ScopeExclusion
	GateReconciled          = compare.Reconciled
	GateError               = compare.GateError
	Percentiles             = compare.Percentiles
	TransportHists          = compare.TransportHists
	CompareTransportMetrics = compare.TransportMetrics

	CollectOptions   = collect.Options
	CollectResult    = collect.Result
	CollectErrSample = collect.ErrorSample

	ConcurrencyEvent    = transport.ConcurrencyEvent
	ConcurrencySnapshot = transport.ConcurrencySnapshot

	Dist = stats.Dist
	Hist = stats.Hist
)

const (
	StatDistance = probe.StatDistance
	StatPValue   = probe.StatPValue
)

var (
	DefaultMinN    = config.DefaultMinN
	ReservedFields = config.ReservedFields
)

// AllProbeIDs 返回当前引擎支持的全部标准探针 ID（固定排序）。
func AllProbeIDs() []string {
	return []string{"onetoken", "tokenizer", "needle", "think-effort", "toolcall", "numrandom"}
}

// GetProbe 按 ID 查询探针实现。
func GetProbe(id string) (Probe, bool) {
	return probe.Get(id)
}

// —— 题库与计划构建 ——

// LoadSuite 从磁盘路径读取并校验题库。
func LoadSuite(path, wantSHA256 string) (*SuiteFile, error) {
	return suite.Load(path, wantSHA256)
}

// ParseSuite 直接从内存 YAML 字节解析并校验题库。
func ParseSuite(data []byte, wantSHA256 string) (*SuiteFile, error) {
	return suite.Parse(data, wantSHA256)
}

// SuiteItemsMap 提取配置校验所需的探针题目元信息映射。
func SuiteItemsMap(st *SuiteFile) map[string][]SuiteItemInfo {
	out := make(map[string][]SuiteItemInfo, len(st.Probes))
	for pid, ps := range st.Probes {
		items := make([]SuiteItemInfo, 0, len(ps.Items))
		for _, it := range ps.Items {
			items = append(items, SuiteItemInfo{
				ID:             it.ID,
				ThinkingEffort: ps.ThinkingEffortOf(it),
			})
		}
		out[pid] = items
	}
	return out
}

// cloneConfig 复制配置并独立复制 Protocols 切片：ApplyDefaults 会原地补写
// 协议 capabilities 与 runtime 缺省值，SDK 入口必须保证不污染调用方原始对象，
// 同一 *ConfigFile 被多 goroutine 并发传入时也不产生数据竞争。
func cloneConfig(cfg *ConfigFile) *ConfigFile {
	cp := *cfg
	if len(cfg.Target.Protocols) > 0 {
		cp.Target.Protocols = append([]ProtocolConfig(nil), cfg.Target.Protocols...)
	}
	return &cp
}

// ValidateInMemory 校验内存构造的采集配置与题库（返回全部非阻断警告切片）。
// 不修改调用方传入的 cfg。
func ValidateInMemory(cfg *ConfigFile, st *SuiteFile, hasInlineAPIKey bool) ([]string, error) {
	cp := cloneConfig(cfg)
	cp.ApplyDefaults()
	var warnings []string
	err := cp.ValidateInMemory(SuiteItemsMap(st), hasInlineAPIKey, func(w string) {
		warnings = append(warnings, w)
	})
	return warnings, err
}

// PlanSummary 计划摘要（含 plan_digest、逐探针 digest 与干跑请求/token 估算）。
type PlanSummary struct {
	Plan            *CollectionPlan   `json:"plan"`
	CanonicalJSON   []byte            `json:"canonical_json"`
	PlanDigest      string            `json:"plan_digest"`
	ProbeDigests    map[string]string `json:"probe_digests"`
	TotalRequests   int               `json:"total_requests"`
	EstimatedTokens int               `json:"estimated_tokens"`
	ProbeRequests   map[string]int    `json:"probe_requests"`
}

// BuildPlanSummary 构建采集计划、计算确定性 plan_digest 并估算请求预算（不联网不落盘，不修改调用方 cfg）。
func BuildPlanSummary(cfg *ConfigFile, st *SuiteFile) (*PlanSummary, error) {
	cp := cloneConfig(cfg)
	cp.ApplyDefaults()
	if cp.Version == 0 {
		cp.Version = 1
	}
	// 若仅计算计划摘要而尚未绑定真实端点，填充最小占位以跑通 dry-run 展开
	if cp.Target.BaseURL == "" {
		cp.Target.BaseURL = "https://placeholder.invalid"
	}
	if cp.Target.Model == "" {
		cp.Target.Model = "placeholder"
	}
	if len(cp.Target.Protocols) == 0 {
		cp.Target.Protocols = []ProtocolConfig{{
			ID:           "openai-chat",
			Weight:       1,
			Capabilities: Capabilities{Stream: true, Tools: true, Thinking: true, Temperature: true, Present: true},
			Transport:    TransportMix{Stream: 0.5, NonStream: 0.5},
			Thinking: ThinkingBlock{
				Disabled: ThinkingMode{BodyOverrides: map[string]any{}},
				Enabled: ThinkingMode{
					EffortMap:     map[string]any{"low": "low", "medium": "medium", "high": "high"},
					BodyOverrides: map[string]any{"reasoning_effort": "${thinking_effort}"},
				},
			},
		}}
	}

	built, err := plan.Build(cp, st)
	if err != nil {
		return nil, err
	}
	digest, canonical, err := built.Digest()
	if err != nil {
		return nil, err
	}
	probeDigests := make(map[string]string, len(built.Probes))
	for id := range built.Probes {
		if d, err := built.ProbeDigest(id); err == nil {
			probeDigests[id] = d
		}
	}

	dryRes, err := collect.Run(context.Background(), cp, st, collect.Options{
		DryRun:    true,
		DryRunOut: io.Discard,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return nil, err
	}
	return &PlanSummary{
		Plan:            built,
		CanonicalJSON:   canonical,
		PlanDigest:      digest,
		ProbeDigests:    probeDigests,
		TotalRequests:   dryRes.TotalRequests,
		EstimatedTokens: dryRes.EstimatedTokens,
		ProbeRequests:   dryRes.ProbeRequests,
	}, nil
}

// —— 在线采集与端点探活 ——

// Collect 执行一次在线采集并将证据写入 opts.OutputPath（支持断点续跑、内存 APIKey 与 AIMD 并发回调）。
// 不修改调用方传入的 cfg；主动取消时返回已采集部分与 context.Canceled/DeadlineExceeded。
func Collect(ctx context.Context, cfg *ConfigFile, st *SuiteFile, opts CollectOptions) (*CollectResult, error) {
	cp := cloneConfig(cfg)
	cp.ApplyDefaults()
	return collect.Run(ctx, cp, st, opts)
}

// EndpointProbeItem 单协议单传输模式的探活结果。
type EndpointProbeItem struct {
	Protocol      string `json:"protocol"`
	TransportMode string `json:"transport_mode"`
	Success       bool   `json:"success"`
	HTTPCode      int    `json:"http_code"`
	ErrorKind     string `json:"error_kind,omitempty"`
	ErrorMessage  string `json:"error_message,omitempty"`
	LatencyMs     int    `json:"latency_ms"`
	// ThinkingMode 实际发出的思考参数形态：configured_disabled（按端点配置的关闭块）
	// / omitted（请求体不带任何思考控制字段：端点本来没配，或已配写法被拒后回退）。
	ThinkingMode string `json:"thinking_mode,omitempty"`
	// ThinkingRejected 端点拒绝已配关闭写法时的原始报错。仅在回退成功时保留 ——
	// 那才证明「方言被拒」是唯一障碍；探活通过不代表这套写法可用，需据此订正配置。
	ThinkingRejected string   `json:"thinking_rejected,omitempty"`
	TtftMs           *int     `json:"ttft_ms,omitempty"`
	Tps              *float64 `json:"tps,omitempty"`
	ContentPreview   string   `json:"content_preview,omitempty"`
	ReasoningPreview string   `json:"reasoning_preview,omitempty"`
	PromptTokens     int      `json:"prompt_tokens"`
	CompletionTokens int      `json:"completion_tokens"`
	ReasoningTokens  int      `json:"reasoning_tokens"`
	CachedTokens     int      `json:"cached_tokens"`
}

// ProbeEndpoint 复用 TV 原生协议适配器与传输层对 Target 配置执行最小连通性与能力探活。
func ProbeEndpoint(ctx context.Context, target TargetConfig, apiKey string, timeoutSec int) ([]EndpointProbeItem, error) {
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	if target.Request.TemperatureField == "" {
		target.Request.TemperatureField = "temperature"
	}
	client := transport.New(transport.Options{
		MaxConcurrency: 2,
		TimeoutSec:     timeoutSec,
		MaxAttempts:    1,
	})
	maxTok := 64

	var results []EndpointProbeItem
	for _, proto := range target.Protocols {
		if proto.Weight <= 0 {
			continue
		}
		ad, ok := adapter.Get(proto.ID)
		if !ok {
			results = append(results, EndpointProbeItem{
				Protocol:     proto.ID,
				ErrorKind:    "protocol",
				ErrorMessage: fmt.Sprintf("未知协议适配器: %s", proto.ID),
			})
			continue
		}
		mode := "non_stream"
		if proto.Transport.Stream > 0 && proto.Capabilities.Stream {
			mode = "stream"
		}
		mergedOverrides := adapter.DeepMerge(target.Request.BodyOverrides, proto.Thinking.Disabled.BodyOverrides)
		task := transport.Task{
			Adapter: ad,
			BaseURL: target.BaseURL,
			APIKey:  apiKey,
			Logical: adapter.LogicalRequest{
				Model:            target.Model,
				System:           "Reply concisely.",
				Prompt:           "Echo exactly: Hello TV-Watch",
				MaxTokens:        &maxTok,
				Stream:           mode == "stream",
				Path:             proto.Path,
				TemperatureField: target.Request.TemperatureField,
			},
			Thinking:      adapter.ThinkingBlock{BodyOverrides: mergedOverrides},
			TransportMode: mode,
			RedactSecret:  apiKey,
		}
		res := client.Do(ctx, task)
		thinkingMode := "omitted"
		if hasThinkingControls(mergedOverrides) {
			thinkingMode = "configured_disabled"
		}
		thinkingRejected := ""
		if thinkingMode == "configured_disabled" && dialectRejected(res) {
			// 端点明确拒绝了这套关闭思考写法（常开思考模型要求 adaptive）：回退为
			// 真 omit 再试一次 —— 连通性不该被端点自己的方言判死。
			omit := task
			omit.Thinking = adapter.ThinkingBlock{
				BodyOverrides: stripKeys(target.Request.BodyOverrides, thinkingControlKeys...),
			}
			omitRes := client.Do(ctx, omit)
			if omitRes.ErrorKind == "" {
				// 回退成功才证明「方言被拒」就是原因，此时保留原始报错便于订正配置。
				thinkingRejected = res.ErrorMsg
			}
			res = omitRes
			thinkingMode = "omitted"
		}
		item := EndpointProbeItem{
			Protocol:         proto.ID,
			TransportMode:    mode,
			Success:          res.ErrorKind == "",
			HTTPCode:         res.HTTPCode,
			ErrorKind:        res.ErrorKind,
			ErrorMessage:     res.ErrorMsg,
			LatencyMs:        res.LatencyMs,
			ThinkingMode:     thinkingMode,
			ThinkingRejected: thinkingRejected,
			ContentPreview:   truncateRunes(res.Response.Content, 160),
			ReasoningPreview: truncateRunes(res.Response.ReasoningContent, 160),
			PromptTokens:     res.Response.Usage.Prompt,
			CompletionTokens: res.Response.Usage.Completion,
			ReasoningTokens:  res.Response.Usage.Reasoning,
			CachedTokens:     res.Response.Usage.Cached,
		}
		if mode == "stream" && res.TtftMs >= 0 {
			v := res.TtftMs
			item.TtftMs = &v
		}
		if mode == "stream" && res.Tps > 0 {
			v := res.Tps
			item.Tps = &v
		}
		results = append(results, item)
	}
	if len(results) == 0 {
		return nil, fmt.Errorf("未配置任何 weight > 0 的协议")
	}
	return results, nil
}

// hasThinkingControls 请求体里是否带任何思考控制字段。没带就不存在「方言被拒」
// 这回事，此时的 400 必须按原样判失败。
func hasThinkingControls(overrides map[string]any) bool {
	for _, k := range thinkingControlKeys {
		if _, ok := overrides[k]; ok {
			return true
		}
	}
	return false
}

// dialectRejected 端点是否明确拒绝了请求体本身。只有 400 / 422 属于这类语义；
// 401 / 403 / 404 / 429 与 5xx、超时、连接错误都与思考方言无关，回退只会把一次
// 真实故障变成两次请求。
func dialectRejected(res transport.Result) bool {
	if res.ErrorKind != "http_4xx" {
		return false
	}
	return res.HTTPCode == http.StatusBadRequest || res.HTTPCode == http.StatusUnprocessableEntity
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// —— 离线证据读取、可比性闸门、对比与统计原语 ——

// ReadRawData 从文件路径读取 .rawdata.jsonl.gz。
func ReadRawData(path string) (*RawDataFile, error) {
	return rawdata.Read(path)
}

// ReadRawDataStream 从 gzip 字节流读取 rawData。
func ReadRawDataStream(r io.Reader) (*RawDataFile, error) {
	return rawdata.ReadStream(r)
}

// Gate 执行可比性闸门校验与子集调和。
func Gate(a, b *RawDataFile, allowSubset bool) (*GateReconciled, error) {
	return compare.Gate(a, b, allowSubset)
}

// PairCells 将两份 rawData 在指定探针下配对为确定性排序的 CellPair 切片。
func PairCells(a, b *RawDataFile, probeID string, cellKey []string, subset bool) []CellPair {
	return compare.PairCells(a, b, probeID, cellKey, subset)
}

// Compare 离线比较两份 rawData。
func Compare(a, b *RawDataFile, thresholds map[string]float64, cfg *ConfigFile, opts CompareOptions) (*CompareResult, error) {
	return compare.RunWith(a, b, thresholds, cfg, opts)
}

// 统计原语转出，保证上层 ROC/标定与底层探针算法绝对一致。
var (
	JSD               = stats.JSD
	FromSamples       = stats.FromSamples
	HellingerSmoothed = stats.HellingerSmoothed
	Chi2Homogeneity   = stats.Chi2Homogeneity
	MannWhitneyU      = stats.MannWhitneyU
	FisherCombine     = stats.FisherCombine
	JointHist         = stats.JointHist
)
