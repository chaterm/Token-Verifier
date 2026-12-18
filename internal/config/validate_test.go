package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTemp 落一个临时 YAML 并 Load。
func writeTemp(t *testing.T, content string) *File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tv.yaml")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return f
}

// baseYAML 一份最小合法配置；各测试在此基础上改。
const baseYAML = `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: example-model
  protocols:
    - id: openai-chat
      weight: 1.0
      transport: { stream: 1.0, non_stream: 0.0 }
suite:
  path: `

// makeSuite 配一份带 onetoken 题的 suite，返回其路径。
func makeSuite(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "suite.yaml")
	content := `suite_version: v1
probes:
  onetoken:
    normalize: number
    items:
      - id: ot.v1.001
        prompt: "说一个数"
`
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// suiteItemsOf 从 makeSuite 的内容构造校验用的题目信息。
func onetokenItems() map[string][]SuiteItemInfo {
	return map[string][]SuiteItemInfo{
		"onetoken": {{ID: "ot.v1.001"}},
	}
}

func TestMain(m *testing.M) {
	os.Setenv("TV_TEST_KEY", "sk-test-dummy")
	os.Exit(m.Run())
}

func TestValidateOK(t *testing.T) {
	cfg := writeTemp(t, baseYAML+makeSuite(t)+`
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, max_tokens: 16, context_buckets: [0] }
`)
	warns := []string{}
	if err := cfg.Validate(onetokenItems(), func(s string) { warns = append(warns, s) }); err != nil {
		t.Fatalf("合法配置不应报错: %v", err)
	}
	if len(warns) != 0 {
		t.Errorf("不应有警告: %v", warns)
	}
}

func TestValidateStructuralErrors(t *testing.T) {
	suitePath := makeSuite(t)
	cases := []struct {
		name    string
		mutate  func(y string) string
		wantSub string
	}{
		{"版本错", func(y string) string { return strings.Replace(y, "version: 1", "version: 2", 1) }, "version"},
		{"base_url空", func(y string) string { return strings.Replace(y, "https://api.example.com", "", 1) }, "base_url"},
		{"base_url非法", func(y string) string { return strings.Replace(y, "https://api.example.com", "ftp://x", 1) }, "base_url"},
		{"api_key_env空", func(y string) string { return strings.Replace(y, "TV_TEST_KEY", "", 1) }, "api_key_env"},
		{"model空", func(y string) string { return strings.Replace(y, "example-model", "", 1) }, "model"},
		{"协议未知", func(y string) string { return strings.Replace(y, "openai-chat", "bogus-proto", 1) }, "未知协议"},
		{"transport全零", func(y string) string {
			return strings.Replace(y, "stream: 1.0, non_stream: 0.0", "stream: 0.0, non_stream: 0.0", 1)
		}, "transport"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			y := tc.mutate(baseYAML + suitePath + `
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, max_tokens: 16, context_buckets: [0] }
`)
			cfg := writeTemp(t, y)
			err := cfg.Validate(onetokenItems(), func(string) {})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("err = %v, want 含 %q", err, tc.wantSub)
			}
		})
	}
}

func TestValidateAPIKeyEnvMissing(t *testing.T) {
	os.Unsetenv("TV_TEST_KEY")
	defer os.Setenv("TV_TEST_KEY", "sk-test-dummy")
	cfg := writeTemp(t, baseYAML+makeSuite(t)+`
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, max_tokens: 16, context_buckets: [0] }
`)
	if err := cfg.Validate(onetokenItems(), func(string) {}); err == nil {
		t.Fatal("环境变量未设置应报错")
	}
}

func TestValidateProbeErrors(t *testing.T) {
	suitePath := makeSuite(t)
	cases := []struct {
		name    string
		probes  string
		wantSub string
	}{
		{"无启用探针", "onetoken: { enabled: false }", "至少一个探针"},
		{"repeats零", "onetoken: { enabled: true, repeats: 0, context_buckets: [0] }", "repeats"},
		{"buckets空", "onetoken: { enabled: true, repeats: 1 }", "context_buckets"},
		{"buckets非递增", "onetoken: { enabled: true, repeats: 1, context_buckets: [100, 50] }", "严格递增"},
		{"题库无题", "tokenizer: { enabled: true, repeats: 1, context_buckets: [0] }", "不存在该探针"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeTemp(t, baseYAML+suitePath+"\nprobes:\n  "+tc.probes+"\n")
			err := cfg.Validate(onetokenItems(), func(string) {})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("err = %v, want 含 %q", err, tc.wantSub)
			}
		})
	}
}

func TestValidateEffortMapMissingLevel(t *testing.T) {
	suitePath := makeSuite(t)
	cfg := writeTemp(t, baseYAML+suitePath+`
probes:
  think-effort: { enabled: true, repeats: 10, context_buckets: [0] }
`)
	items := map[string][]SuiteItemInfo{
		"think-effort": {{ID: "te.1", ThinkingEffort: "high"}},
	}
	err := cfg.Validate(items, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "effort_map") {
		t.Errorf("缺 effort_map 级别应报错: %v", err)
	}
}

func TestValidateReservedFields(t *testing.T) {
	suitePath := makeSuite(t)
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 1.0
      transport: { stream: 1.0, non_stream: 0.0 }
  request:
    body_overrides: { model: hacked }
suite:
  path: ` + suitePath + `
probes:
  onetoken: { enabled: true, repeats: 20, context_buckets: [0] }
`
	cfg := writeTemp(t, y)
	err := cfg.Validate(onetokenItems(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "保留字段") {
		t.Errorf("body_overrides 含 model 应报错: %v", err)
	}
}

func TestValidateTemperatureFieldConflict(t *testing.T) {
	suitePath := makeSuite(t)
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 1.0
      transport: { stream: 1.0, non_stream: 0.0 }
      thinking:
        enabled:
          effort_map: { low: low }
          body_overrides: { temperature: "${thinking_effort}" }
  request:
    temperature_field: temperature
suite:
  path: ` + suitePath + `
probes:
  onetoken: { enabled: true, repeats: 20, context_buckets: [0] }
`
	cfg := writeTemp(t, y)
	err := cfg.Validate(onetokenItems(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "同一路径") {
		t.Errorf("temperature_field 冲突应报错: %v", err)
	}
}

func TestValidatePlaceholderInDisabled(t *testing.T) {
	suitePath := makeSuite(t)
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 1.0
      transport: { stream: 1.0, non_stream: 0.0 }
      thinking:
        disabled:
          body_overrides: { foo: "${thinking_effort}" }
suite:
  path: ` + suitePath + `
probes:
  onetoken: { enabled: true, repeats: 20, context_buckets: [0] }
`
	cfg := writeTemp(t, y)
	err := cfg.Validate(onetokenItems(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "${thinking_effort}") {
		t.Errorf("disabled 块含占位符应报错: %v", err)
	}
}

func TestValidateWarnings(t *testing.T) {
	suitePath := makeSuite(t)
	cfg := writeTemp(t, baseYAML+suitePath+`
probes:
  onetoken: { enabled: true, repeats: 3, temperature: 0.2, context_buckets: [0] }
`)
	warns := []string{}
	if err := cfg.Validate(onetokenItems(), func(s string) { warns = append(warns, s) }); err != nil {
		t.Fatalf("警告不应阻断: %v", err)
	}
	if len(warns) != 2 {
		t.Errorf("应有两条警告（温度过低 + repeats 不足），得到 %v", warns)
	}
}

func TestCapabilitiesExplicitFalseNotFlipped(t *testing.T) {
	// 显式写全 false（纯文本端点）是合法配置，不能被缺省值翻转成全 true
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 1.0
      capabilities: { stream: false, tools: false, thinking: false, temperature: false, context_window: 0 }
      transport: { stream: 0.0, non_stream: 1.0 }
suite:
  path: ` + makeSuite(t) + `
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, max_tokens: 16, context_buckets: [0] }
`
	cfg := writeTemp(t, y)
	c := cfg.Target.Protocols[0].Capabilities
	if c.Stream || c.Tools || c.Thinking || c.Temperature {
		t.Errorf("显式全 false 被翻转: %+v", c)
	}
	if err := cfg.Validate(onetokenItems(), func(string) {}); err != nil {
		t.Errorf("显式全 false 应通过校验: %v", err)
	}
}

func TestCapabilitiesDefaultsAndPartial(t *testing.T) {
	// 整段缺省 → 全 true
	y1 := `version: 1
target:
  base_url: https://x.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 1.0
      transport: { non_stream: 1.0 }
suite:
  path: ` + makeSuite(t) + `
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, max_tokens: 16, context_buckets: [0] }
`
	cfg1 := writeTemp(t, y1)
	c1 := cfg1.Target.Protocols[0].Capabilities
	if !c1.Stream || !c1.Tools || !c1.Thinking || !c1.Temperature || c1.ContextWindow != 0 {
		t.Errorf("缺省应为全 true + 窗口 0: %+v", c1)
	}

	// 部分给出：只写 stream: false，其余取缺省 true
	y2 := `version: 1
target:
  base_url: https://x.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 1.0
      capabilities: { stream: false }
      transport: { non_stream: 1.0 }
suite:
  path: ` + makeSuite(t) + `
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, max_tokens: 16, context_buckets: [0] }
`
	cfg2 := writeTemp(t, y2)
	c2 := cfg2.Target.Protocols[0].Capabilities
	if c2.Stream || !c2.Tools || !c2.Thinking || !c2.Temperature {
		t.Errorf("部分给出: stream=false 其余 true，得到 %+v", c2)
	}
}

func TestValidateRawLevelFullRejected(t *testing.T) {
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 1.0
      transport: { stream: 1.0 }
suite:
  path: ` + makeSuite(t) + `
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, max_tokens: 16, context_buckets: [0] }
runtime:
  raw_level: full
`
	cfg := writeTemp(t, y)
	err := cfg.Validate(onetokenItems(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "raw_level") {
		t.Errorf("full 档未实现应明确拒绝: %v", err)
	}
}

func TestValidateRawLevelBogus(t *testing.T) {
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 1.0
      transport: { stream: 1.0 }
suite:
  path: ` + makeSuite(t) + `
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, max_tokens: 16, context_buckets: [0] }
runtime:
  raw_level: bogus
`
	cfg := writeTemp(t, y)
	if err := cfg.Validate(onetokenItems(), func(string) {}); err == nil {
		t.Fatal("未知 raw_level 应报错")
	}
}

func TestValidateReservedFieldSystem(t *testing.T) {
	// system 是输出契约的注入点（anthropic 形态为顶层字段），不许被 overrides 覆盖
	suitePath := makeSuite(t)
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 1.0
      transport: { stream: 1.0, non_stream: 0.0 }
  request:
    body_overrides: { system: hacked }
suite:
  path: ` + suitePath + `
probes:
  onetoken: { enabled: true, repeats: 20, context_buckets: [0] }
`
	cfg := writeTemp(t, y)
	err := cfg.Validate(onetokenItems(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "保留字段") {
		t.Errorf("body_overrides 含 system 应报错: %v", err)
	}
}

func TestValidateMinN(t *testing.T) {
	suitePath := makeSuite(t)
	// 显式 min_n < 1 → 报错
	cfg := writeTemp(t, baseYAML+suitePath+`
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, context_buckets: [0], min_n: 0 }
`)
	if err := cfg.Validate(onetokenItems(), func(string) {}); err == nil || !strings.Contains(err.Error(), "min_n") {
		t.Errorf("min_n=0 应报错: %v", err)
	}

	// 自定义 min_n 生效：repeats=5 ≥ min_n=5 → 无警告（默认 min_n=10 时会警告）
	cfg = writeTemp(t, baseYAML+suitePath+`
probes:
  onetoken: { enabled: true, repeats: 5, temperature: 1.0, context_buckets: [0], min_n: 5 }
`)
	warns := []string{}
	if err := cfg.Validate(onetokenItems(), func(s string) { warns = append(warns, s) }); err != nil {
		t.Fatal(err)
	}
	if len(warns) != 0 {
		t.Errorf("repeats 已达自定义 min_n，不应警告: %v", warns)
	}

	// 未写 min_n → 解析为 nil（由调用方取 DefaultMinN）
	cfg = writeTemp(t, baseYAML+suitePath+`
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, context_buckets: [0] }
`)
	if cfg.Probes["onetoken"].MinN != nil {
		t.Errorf("缺省 min_n 应为 nil: %v", *cfg.Probes["onetoken"].MinN)
	}
}

func TestDefaultMinN(t *testing.T) {
	if DefaultMinN["onetoken"] != 10 || DefaultMinN["tokenizer"] != 1 {
		t.Errorf("DefaultMinN = %v, want onetoken:10 tokenizer:1", DefaultMinN)
	}
}

func TestPaddingSeed(t *testing.T) {
	// 未写 padding 段 → nil（调用方取 suite.DefaultPaddingSeed）
	cfg := writeTemp(t, "version: 1\n")
	if cfg.Padding.Seed != nil {
		t.Errorf("缺省 padding.seed 应为 nil: %v", *cfg.Padding.Seed)
	}
	// 写了 padding.seed → 解析生效
	cfg = writeTemp(t, "version: 1\npadding:\n  seed: 42\n")
	if cfg.Padding.Seed == nil || *cfg.Padding.Seed != 42 {
		t.Errorf("padding.seed = %v, want 42", cfg.Padding.Seed)
	}
	// seed: 0 是显式合法值（与未写区分）
	cfg = writeTemp(t, "version: 1\npadding:\n  seed: 0\n")
	if cfg.Padding.Seed == nil || *cfg.Padding.Seed != 0 {
		t.Errorf("padding.seed=0 应解析为显式 0: %v", cfg.Padding.Seed)
	}
}

func TestValidateThinkEffortPerProtocolWarning(t *testing.T) {
	// think-effort 的 cell 按协议分层：weight 0.2 × repeats 10 = 期望 2 < min_n 5
	// → 该协议应有警告；weight 0.8 × 10 = 8 ≥ 5 → 不警告
	suitePath := filepath.Join(t.TempDir(), "te-suite.yaml")
	if err := os.WriteFile(suitePath, []byte(`suite_version: v1
probes:
  think-effort:
    normalize: none
    items:
      - id: te.v1.001
        prompt: "想清楚再答"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := writeTemp(t, `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      weight: 0.8
      transport: { stream: 0.0, non_stream: 1.0 }
    - id: anthropic-messages
      weight: 0.2
      transport: { stream: 1.0, non_stream: 0.0 }
suite:
  path: `+suitePath+`
probes:
  think-effort: { enabled: true, repeats: 10, temperature: 1.0, context_buckets: [0] }
`)
	items := map[string][]SuiteItemInfo{"think-effort": {{ID: "te.v1.001"}}}
	var warns []string
	if err := cfg.Validate(items, func(s string) { warns = append(warns, s) }); err != nil {
		t.Fatalf("警告不应阻断: %v", err)
	}
	found := false
	for _, w := range warns {
		if strings.Contains(w, "anthropic-messages") && strings.Contains(w, "think-effort") {
			found = true
		}
		if strings.Contains(w, "openai-chat") && strings.Contains(w, "期望样本") {
			t.Errorf("openai-chat 份额 8 ≥ 5，不应有分层警告: %s", w)
		}
	}
	if !found {
		t.Errorf("anthropic-messages 期望样本 2 < min_n 5 应有警告，得到 %v", warns)
	}
}

func TestValidateThresholdBucketKeys(t *testing.T) {
	suitePath := makeSuite(t)
	base := baseYAML + suitePath + `
probes:
  onetoken: { enabled: true, repeats: 20, temperature: 1.0, max_tokens: 16, context_buckets: [0, 8000] }
thresholds:
  onetoken: 0.15
`
	// 合法档位键
	cfg := writeTemp(t, base+"  onetoken.8000: 0.12\n")
	if err := cfg.Validate(onetokenItems(), func(string) {}); err != nil {
		t.Errorf("合法档位键不应报错: %v", err)
	}
	// 档位不在 context_buckets 内
	cfg = writeTemp(t, base+"  onetoken.8001: 0.12\n")
	err := cfg.Validate(onetokenItems(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "8001") {
		t.Errorf("档位笔误应报错并指名: %v", err)
	}
	// 非法档位后缀
	cfg = writeTemp(t, base+"  onetoken.abc: 0.12\n")
	err = cfg.Validate(onetokenItems(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "档位后缀") {
		t.Errorf("非法后缀应报错: %v", err)
	}
	// 未启用/未知探针的档位键宽容忽略（与判定侧一致）
	cfg = writeTemp(t, base+"  nosuch.8001: 0.12\n")
	if err := cfg.Validate(onetokenItems(), func(string) {}); err != nil {
		t.Errorf("未知探针档位键应忽略: %v", err)
	}
}

// ValidateStructure 必须能在「不加载题库」的前提下跑完所有结构性检查。
// 此前 CLI 先 suite.Load 再 Validate，配置缺 suite.path 时报出来的是
// `open : The system cannot find the file specified.` —— 空路径的 OS 错误，
// 把「配置缺字段」伪装成「文件不存在」。
func TestValidateStructureNeedsNoSuite(t *testing.T) {
	t.Setenv("TV_TEST_KEY", "sk-test")

	// 缺 suite.path：必须报字段名，而不是 OS 层的文件错误
	noSuite := `version: 1
target:
  base_url: https://x.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: openai-chat
      path: /v1/chat/completions
      weight: 1
      transport: { stream: 0, non_stream: 1 }
probes:
  onetoken:
    enabled: true
    repeats: 1
    context_buckets: [0]
`
	err := writeTemp(t, noSuite).ValidateStructure()
	if err == nil {
		t.Fatal("缺 suite.path 应报错")
	}
	if !strings.Contains(err.Error(), "suite.path") {
		t.Errorf("应指名 suite.path 字段，得到: %v", err)
	}
	if strings.Contains(err.Error(), "open ") || strings.Contains(err.Error(), "cannot find") {
		t.Errorf("不应泄露 OS 层文件错误: %v", err)
	}

	// base_url 非法：同样应在结构性阶段被拦下
	badURL := strings.Replace(noSuite, "https://x.example.com", "not-a-url", 1)
	err = writeTemp(t, badURL).ValidateStructure()
	if err == nil || !strings.Contains(err.Error(), "base_url") {
		t.Errorf("非法 base_url 应报错并指名字段: %v", err)
	}
}

// ValidateStructure 是 Validate 的前缀：结构合法的配置不应被它拦下。
func TestValidateStructurePassesOnValidConfig(t *testing.T) {
	t.Setenv("TV_TEST_KEY", "sk-test")
	cfg := writeTemp(t, baseYAML+makeSuite(t)+"\n")
	if err := cfg.ValidateStructure(); err != nil {
		t.Errorf("合法配置不应被结构性校验拦下: %v", err)
	}
}

// config.Load 的错误必须自带文件名、不再泄露 OS 原文：
// 「读取配置文件失败: open X: The system cannot find ...」这条把路径
// 藏在 OS 措辞里，题库文件错误「读取题库失败: open X」则连文件名都没有。
func TestLoadErrorMessagesIncludePath(t *testing.T) {
	dir := t.TempDir()

	// 文件不存在：含文件名 + 中文措辞，不含 OS 原文
	missing := filepath.Join(dir, "nope.yaml")
	_, err := Load(missing)
	if err == nil {
		t.Fatal("文件不存在应报错")
	}
	if !strings.Contains(err.Error(), "nope.yaml") {
		t.Errorf("错误应含文件名: %v", err)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("应仍能 errors.Is(sk-NotExist) 供调用方判定: %v", err)
	}
	for _, leaked := range []string{"The system cannot find", "no such file"} {
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("不应泄露 OS 原文 %q: %v", leaked, err)
		}
	}

	// YAML 语法错误：必须指出是哪个文件
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("target: [unclosed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Load(bad)
	if err == nil {
		t.Fatal("语法错误应报错")
	}
	if !strings.Contains(err.Error(), "bad.yaml") {
		t.Errorf("解析失败应含文件名: %v", err)
	}
}

// 备选方言与主块同等校验：它们同样会被探针渲染成真实请求体。
func TestValidateAlternativesReservedField(t *testing.T) {
	suitePath := makeSuite(t)
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: anthropic-messages
      weight: 1.0
      transport: { stream: 1.0, non_stream: 0.0 }
      thinking:
        enabled:
          effort_map: { low: low }
          body_overrides: { thinking: { type: adaptive } }
      thinking_alternatives:
        - enabled:
            effort_map: { low: 1024 }
            body_overrides: { model: hack }
suite:
  path: ` + suitePath + `
probes:
  onetoken: { enabled: true, repeats: 20, context_buckets: [0] }
`
	cfg := writeTemp(t, y)
	err := cfg.Validate(onetokenItems(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "保留字段") {
		t.Errorf("备选块含保留字段应报错: %v", err)
	}
	if err != nil && !strings.Contains(err.Error(), "thinking_alternatives[0]") {
		t.Errorf("错误信息应定位到备选块: %v", err)
	}
}

func TestValidateAlternativesPlaceholderInDisabled(t *testing.T) {
	suitePath := makeSuite(t)
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: anthropic-messages
      weight: 1.0
      transport: { stream: 1.0, non_stream: 0.0 }
      thinking:
        enabled:
          effort_map: { low: low }
          body_overrides: { thinking: { type: adaptive } }
      thinking_alternatives:
        - disabled:
            body_overrides: { foo: "${thinking_effort}" }
suite:
  path: ` + suitePath + `
probes:
  onetoken: { enabled: true, repeats: 20, context_buckets: [0] }
`
	cfg := writeTemp(t, y)
	err := cfg.Validate(onetokenItems(), func(string) {})
	if err == nil || !strings.Contains(err.Error(), "${thinking_effort}") {
		t.Errorf("备选 disabled 块含占位符应报错: %v", err)
	}
}

// 备选不要求覆盖题目用到的 effort 级别：正式采集只用主块。
func TestValidateAlternativesNeedNotCoverSuiteEfforts(t *testing.T) {
	suitePath := makeSuite(t)
	y := `version: 1
target:
  base_url: https://api.example.com
  api_key_env: TV_TEST_KEY
  model: m
  protocols:
    - id: anthropic-messages
      weight: 1.0
      transport: { stream: 1.0, non_stream: 0.0 }
      thinking:
        enabled:
          effort_map: { low: low, medium: medium, high: high }
          body_overrides: { output_config: { effort: "${thinking_effort}" } }
      thinking_alternatives:
        - enabled:
            effort_map: { high: 16384 }
            body_overrides: { thinking: { type: enabled, budget_tokens: "${thinking_effort}" } }
suite:
  path: ` + suitePath + `
probes:
  onetoken: { enabled: true, repeats: 20, context_buckets: [0] }
`
	cfg := writeTemp(t, y)
	if err := cfg.Validate(onetokenItems(), func(string) {}); err != nil {
		t.Fatalf("备选缺档位不应报错: %v", err)
	}
	if len(cfg.Target.Protocols[0].ThinkingAlternatives) != 1 {
		t.Fatalf("备选应被解析: %+v", cfg.Target.Protocols[0].ThinkingAlternatives)
	}
}

// config.example.yaml 是用户抄配置的起点，必须始终可加载并通过结构校验 ——
// 示例写坏（比如 effort_map 类型与 body_overrides 形态对不上）比没有示例更糟。
func TestExampleConfigStaysValid(t *testing.T) {
	t.Setenv("TARGET_API_KEY", "sk-dummy")
	f, err := Load(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("config.example.yaml 加载失败: %v", err)
	}
	// 示例里的 suite.path 相对仓库根，测试跑在 internal/config 下；换成临时题库
	// 只为让结构校验走完，题库本身不是本用例的检查对象。
	f.Suite.Path = makeSuite(t)
	if err := f.ValidateStructure(); err != nil {
		t.Fatalf("config.example.yaml 结构校验失败: %v", err)
	}
	for i, p := range f.Target.Protocols {
		if p.ID != "anthropic-messages" {
			continue
		}
		if len(p.ThinkingAlternatives) == 0 {
			t.Errorf("protocols[%d] 应演示 thinking_alternatives", i)
		}
		// effort_map 的值类型必须与 body_overrides 的形态自洽：字符串档位配
		// budget_tokens 会渲染出 budget_tokens: "low"，端点必 400。
		for _, blk := range append([]ThinkingBlock{p.Thinking}, p.ThinkingAlternatives...) {
			th, _ := blk.Enabled.BodyOverrides["thinking"].(map[string]any)
			if _, hasBudget := th["budget_tokens"]; !hasBudget {
				continue
			}
			for k, v := range blk.Enabled.EffortMap {
				if _, isString := v.(string); isString {
					t.Errorf("protocols[%d] effort_map[%q] 是字符串档位却注入 budget_tokens，形态不自洽", i, k)
				}
			}
		}
	}
}
