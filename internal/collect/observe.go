// observe：采集期的观测提取（Observe 前移是硬性要求 ——
// digest 档 rawData 不保留原文，所有比较统计必须仅凭 observation 可算）。
// 每个探针一个函数：统一 Response → 落盘的 observation JSON。
package collect

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/chaterm/token-verifier/internal/adapter"
	"github.com/chaterm/token-verifier/internal/probe"
	"github.com/chaterm/token-verifier/internal/suite"
)

// ObserveOnetoken 提取 onetoken 观测：答案文本按题目规则归一化 → {"value": "..."}。
// jsonField 非空（输出契约生效）时先做 JSON 解包（三级容错，失败回退原文，
// 见 jsonanswer.go），再归一化。归一化后为空说明响应里没有可统计的内容
// （如全空白），按错误处理。
// 未来带 normalize 的新探针的 Observe 同样先调 extractJSONAnswer 解包。
func ObserveOnetoken(resp adapter.Response, norm *suite.Normalizer, normalizeRule, jsonField string) (json.RawMessage, error) {
	content := resp.Content
	if jsonField != "" {
		content, _ = extractJSONAnswer(content, jsonField)
	}
	value := norm.Apply(normalizeRule, content)
	if value == "" {
		return nil, fmt.Errorf("归一化后答案为空（响应无内容或不含可提取值）")
	}
	b, err := json.Marshal(map[string]string{"value": value})
	if err != nil {
		return nil, err
	}
	return b, nil
}

// ObserveTokenizer 提取 tokenizer 观测：服务端上报的输入 token 数。
// prompt_tokens 为 0 说明响应缺 usage 或端点没填，无法作为指纹，按错误处理。
func ObserveTokenizer(resp adapter.Response) (json.RawMessage, error) {
	if resp.Usage.Prompt <= 0 {
		return nil, fmt.Errorf("响应缺少有效的输入 token 数（usage.prompt=%d）", resp.Usage.Prompt)
	}
	b, err := json.Marshal(map[string]int{"prompt_tokens": resp.Usage.Prompt})
	if err != nil {
		return nil, err
	}
	return b, nil
}

// ObserveNeedle 提取 needle 观测：逐埋点标记判大小写不敏感子串包含，
// → {"matched": [true, false, ...]}。matched 是按位置序号对齐的布尔数组
// 而非单值 —— 一个埋点就是一个统计单元（SPEC-RAWDATA §7 的布尔语义按埋点
// 细化），细粒度观测保留定位信息（哪个位置漏了），比较侧按埋点粒度
// 聚合命中数做卡方。markers 为该题按位置序号升序的派生标记。
func ObserveNeedle(resp adapter.Response, markers []string) (json.RawMessage, error) {
	if len(markers) == 0 {
		return nil, fmt.Errorf("题目未派生埋点标记（needle_positions 为空）")
	}
	lower := strings.ToLower(resp.Content)
	matched := make([]bool, len(markers))
	for i, m := range markers {
		matched[i] = strings.Contains(lower, strings.ToLower(m))
	}
	b, err := json.Marshal(map[string]any{"matched": matched})
	if err != nil {
		return nil, err
	}
	return b, nil
}

// ObserveThinkEffort 提取 think-effort 观测 → {"reasoning_value": n, "unit": u}。
// 单位由协议静态决定（adapter.ReasoningUnit），不做运行时回退 ——
// 同一 cell 内两侧单位必须一致，否则秩检验失效：
//   - "tokens"：取 usage 上报的思考 token 数。0 在以下两类场景下均为有效行为观测：
//     1) 服务端显式上报了 reasoning_tokens: 0（如 low 档合法不思考，或逆向/阉割链路零思考）；
//     2) 响应含合法 usage 且未交付任何 reasoning_content 思考文本（确系无思考）。
//     唯独整包缺 usage，或交付了非空 reasoning_content 却未拆分上报 reasoning_tokens 时记观测错误，
//     避免将兼容网关未拆分字段误判为零思考。
//   - "chars"：取交付的思考文本 rune 数（anthropic 系：usage 无独立思考
//     字段，但 thinking 块/思考流完整交付）。**0 是有效观测**：思考文本
//     就是观测通道本身，「没交付思考」与「思考为零」对该探针都是降级
//     信号 —— 基准侧交付了思考文本而 B 侧没有时，分布检验能直接判出，
//     记观测错误反而会把降级藏成 inconclusive。
func ObserveThinkEffort(resp adapter.Response, unit string) (json.RawMessage, error) {
	var value int
	if unit == "chars" {
		value = utf8.RuneCountInString(resp.ReasoningContent)
	} else {
		switch {
		case resp.Usage.Reasoning > 0:
			value = resp.Usage.Reasoning
		case resp.Usage.Reasoning < 0:
			return nil, fmt.Errorf("响应上报了非法负思考 token 数（usage.reasoning=%d）", resp.Usage.Reasoning)
		case resp.Usage.HasReasoning:
			value = 0
		case resp.Usage.Prompt <= 0 && resp.Usage.Completion <= 0:
			return nil, fmt.Errorf("响应缺少有效的 usage，无法观测思考 token 数")
		case strings.TrimSpace(resp.ReasoningContent) != "":
			return nil, fmt.Errorf("响应交付了思考文本但未上报独立思考 token 数（usage.reasoning=0）")
		default:
			value = 0
		}
	}
	obs := map[string]any{"reasoning_value": value, "unit": unit}
	if resp.RedactedThinkingBlocks > 0 {
		// 思考被网关隐去（anthropic redacted_thinking）。**不改 reasoning_value**：
		// 载荷是签名/占位而非真实思考文本，计入会让 chars 口径失真、破坏历史基线
		// 可比性。只打标记，让报告能区分「确实没思考」与「思考了但不可见」。
		obs["reasoning_redacted"] = resp.RedactedThinkingBlocks
	}
	b, err := json.Marshal(obs)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// ObserveToolCall 提取 toolcall 观测：首个工具名 + 参数合法性 + 是否并行
// → {"tool": "...", "args_valid": bool, "parallel": bool, "num_calls": n}。
// args_valid：工具名在生效工具集内且参数是合法 JSON object。
// 无工具调用（HTTP 200 正常返回但模型直接回答文本）记为有效行为观测 __none__（num_calls=0）：
// 调不调工具本身属于模型/网关行为分布的一部分，记为 parse 错误会导致全不调用退化为 inconclusive 漏判。
func ObserveToolCall(resp adapter.Response, toolNames []string) (json.RawMessage, error) {
	if len(resp.ToolCalls) == 0 {
		return json.Marshal(map[string]any{
			"tool":       probe.NoToolCallSentinel,
			"args_valid": false,
			"parallel":   false,
			"num_calls":  0,
		})
	}
	first := resp.ToolCalls[0]
	argsValid := false
	known := false
	for _, n := range toolNames {
		if n == first.Name {
			known = true
			break
		}
	}
	if known && json.Valid(first.Args) {
		var m map[string]any
		if err := json.Unmarshal(first.Args, &m); err == nil {
			argsValid = true
		}
	}
	obs := map[string]any{
		"tool":       first.Name,
		"args_valid": argsValid,
		"parallel":   len(resp.ToolCalls) > 1,
		"num_calls":  len(resp.ToolCalls),
	}
	b, err := json.Marshal(obs)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// ObserveNumrandom 提取数字随机序列探针观测：按字母断链提取最长合法整数游程，
// 按 targetCount 截断保留前 N 个整数（模型未按数量停止时丢弃后续失控生成），
// 再校验有效数量达到 min(targetCount, max(80, ceil(0.55*targetCount))) 后落盘自描述结构。
func ObserveNumrandom(resp adapter.Response, minVal, maxVal, targetCount int) (json.RawMessage, error) {
	if minVal < 1 || maxVal <= minVal || targetCount < 1 {
		return nil, fmt.Errorf("numrandom 参数非法: range=[%d,%d] target=%d", minVal, maxVal, targetCount)
	}
	values := extractNumRandomSequence(resp.Content, minVal, maxVal)
	if len(values) > targetCount {
		values = values[:targetCount]
	}
	minValid := int(math.Ceil(0.55 * float64(targetCount)))
	if minValid < 80 {
		minValid = 80
	}
	if minValid > targetCount {
		minValid = targetCount
	}
	if len(values) < minValid {
		return nil, fmt.Errorf("有效整数序列长度不足：提取到 %d 个 [%d,%d] 整数，最低要求 %d（target=%d）",
			len(values), minVal, maxVal, minValid, targetCount)
	}
	obs := map[string]any{
		"values":       values,
		"min_value":    minVal,
		"max_value":    maxVal,
		"target_count": targetCount,
	}
	return json.Marshal(obs)
}

// extractNumRandomSequence 单趟扫描文本提取 [minVal, maxVal] 内的最长连续 ASCII 十进制正整数游程：
//   - 任何 Unicode 字母（如说明文字、Markdown `json` 围栏标签）切断当前游程；
//   - 负数（-12）、小数（3.14）、全角/非 ASCII 数字（１２）整体跳过，不拆成伪正整数；
//   - 越界整数跳过但不切断游程，返回最长一段游程。
func extractNumRandomSequence(s string, minVal, maxVal int) []int {
	runes := []rune(s)
	var best, cur []int
	flush := func() {
		if len(cur) > len(best) {
			best = cur
		}
		cur = nil
	}

	isASCIIDigit := func(r rune) bool { return r >= '0' && r <= '9' }
	isOtherDigit := func(r rune) bool { return !isASCIIDigit(r) && unicode.IsDigit(r) }

	for i := 0; i < len(runes); {
		r := runes[i]
		if unicode.IsLetter(r) {
			flush()
			i++
			continue
		}
		if isOtherDigit(r) {
			for i < len(runes) && (unicode.IsDigit(runes[i]) || runes[i] == '.') {
				i++
			}
			continue
		}
		if isASCIIDigit(r) {
			negOrAttached := i > 0 && (runes[i-1] == '-' || isOtherDigit(runes[i-1]))
			start := i
			for i < len(runes) && isASCIIDigit(runes[i]) {
				i++
			}
			isDecimal := i < len(runes) && runes[i] == '.' && i+1 < len(runes) && isASCIIDigit(runes[i+1])
			if isDecimal {
				i++ // skip '.'
				for i < len(runes) && isASCIIDigit(runes[i]) {
					i++
				}
			}
			trailingOtherDigit := i < len(runes) && isOtherDigit(runes[i])
			if trailingOtherDigit {
				for i < len(runes) && isOtherDigit(runes[i]) {
					i++
				}
			}
			if i < len(runes) && unicode.IsLetter(runes[i]) {
				flush()
				i++
				continue
			}
			if !negOrAttached && !isDecimal && !trailingOtherDigit {
				if v, err := strconv.Atoi(string(runes[start:i])); err == nil && v >= minVal && v <= maxVal {
					cur = append(cur, v)
				}
			}
			continue
		}
		i++
	}
	flush()
	return best
}

// observeFor 按探针 id 分派到对应 Observe 函数。jsonField 非空时先做契约解包；
// needleMarkers / toolNames / reasoningUnit / numRandomSpec 为对应探针的任务级参数（其余探针忽略）。
// 未实现探针的请求不会进入任务队列（collect 层已过滤），这里是兜底。
func observeFor(probeID string, resp adapter.Response, norm *suite.Normalizer, normalizeRule, jsonField string,
	needleMarkers, toolNames []string, reasoningUnit string, numRandomSpec suite.NumRandomSpec) (json.RawMessage, error) {
	switch probeID {
	case "onetoken":
		return ObserveOnetoken(resp, norm, normalizeRule, jsonField)
	case "tokenizer":
		return ObserveTokenizer(resp)
	case "needle":
		return ObserveNeedle(resp, needleMarkers)
	case "think-effort":
		return ObserveThinkEffort(resp, reasoningUnit)
	case "toolcall":
		return ObserveToolCall(resp, toolNames)
	case "numrandom":
		return ObserveNumrandom(resp, numRandomSpec.MinValue, numRandomSpec.MaxValue, numRandomSpec.TargetCount)
	default:
		return nil, fmt.Errorf("探针 %q 的 Observe 未实现", probeID)
	}
}
