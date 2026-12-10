package compare

import (
	"fmt"
	"strings"
	"testing"
)

func nrPlan(qids []string, buckets ...int) map[string]any {
	items := map[string]any{}
	for _, q := range qids {
		items[q] = map[string]any{"min_value": 1, "max_value": 100, "target_count": 40}
	}
	return map[string]any{
		"suite_version": "v6",
		"probes": map[string]any{
			"numrandom": map[string]any{
				"probe_version":      "1",
				"repeats":            1,
				"min_n":              1,
				"observation_schema": "numrandom/v1",
				"cell_key":           []string{"question_id", "context_bucket"},
				"context_buckets":    buckets,
				"question_ids":       qids,
				"numrandom_items":    items,
			},
		},
	}
}

func nrSuccessRecord(qid string, bucket int, vals []int) map[string]any {
	return map[string]any{
		"probe_id": "numrandom", "question_id": qid, "context_bucket": bucket,
		"protocol": "openai-chat", "transport_mode": "non_stream",
		"status": "success",
		"observation": map[string]any{
			"values": vals, "min_value": 1, "max_value": 100, "target_count": 40,
		},
	}
}

func nrErrorRecord(qid string, bucket int, errKind string) map[string]any {
	return map[string]any{
		"probe_id": "numrandom", "question_id": qid, "context_bucket": bucket,
		"protocol": "openai-chat", "transport_mode": "non_stream",
		"status": "error", "http_code": 400, "error_kind": errKind,
		"error_detail": "temperature is invalid",
	}
}

func seqUniform(offset int) []int {
	out := make([]int, 40)
	for i := range out {
		out[i] = ((i*7 + offset) % 100) + 1
	}
	return out
}

func seqSkewed() []int {
	out := make([]int, 40)
	for i := range out {
		out[i] = (i % 3) + 1
	}
	return out
}

func TestRunNumrandomHttpFailuresTriggerCoverageGate(t *testing.T) {
	// 线上渠道6 复现：计划 12 道 numrandom 题，基线 A 12/12 成功，
	// 候选 B 因 HTTP 400 失败 11 题、仅存活 1 题（且单样本序列高度偏态）。
	// 修复前 pairCells 先丢弃 11 道失败题，导致 numrandom 看到 1/1 = 100% >= 80% 误判 fail；
	// 修复后应按期望 12 个 cell 判定 1/12 < 80% -> inconclusive。
	qids := make([]string, 12)
	var recsA, recsB []map[string]any
	for i := 0; i < 12; i++ {
		qids[i] = fmt.Sprintf("nr.%02d", i+1)
		recsA = append(recsA, nrSuccessRecord(qids[i], 128000, seqUniform(i)))
		if i == 0 {
			recsB = append(recsB, nrSuccessRecord(qids[i], 128000, seqSkewed()))
		} else {
			recsB = append(recsB, nrErrorRecord(qids[i], 128000, "http_4xx"))
		}
	}
	plan := nrPlan(qids, 128000)
	a := rawFile{digest: "sha256:aa", plan: plan, records: recsA}.build(t)
	b := rawFile{digest: "sha256:aa", plan: plan, records: recsB}.build(t)

	res, err := Run(a, b, map[string]float64{"numrandom": 0.1314}, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := res.Verdicts[0]
	if v.Verdict != "inconclusive" {
		t.Fatalf("verdict = %s (stat=%v ratio=%v), want inconclusive", v.Verdict, v.Statistic, v.Ratio)
	}
	if v.Statistic != nil || v.Ratio != nil {
		t.Errorf("inconclusive 不应携带 Statistic/Ratio: stat=%v ratio=%v", v.Statistic, v.Ratio)
	}
	if !strings.Contains(v.Note, "覆盖率不足") {
		t.Errorf("note 应提示覆盖率不足, got: %s", v.Note)
	}
	if res.Compared != 0 {
		t.Errorf("compared = %d, want 0", res.Compared)
	}
}

func TestRunNumrandomBothBrokenRunsTriggerCoverageGate(t *testing.T) {
	// 自洽窗口 / 自相关矩阵场景：两份残损 Run 互比（B1 仅 2/12 成功，B2 仅 1/12 成功），
	// 即使共同存活 1 题也必须判 1/12 < 80% -> inconclusive。
	qids := make([]string, 12)
	var recs1, recs2 []map[string]any
	for i := 0; i < 12; i++ {
		qids[i] = fmt.Sprintf("nr.%02d", i+1)
		if i <= 1 {
			recs1 = append(recs1, nrSuccessRecord(qids[i], 128000, seqUniform(i)))
		} else {
			recs1 = append(recs1, nrErrorRecord(qids[i], 128000, "http_4xx"))
		}
		if i == 0 {
			recs2 = append(recs2, nrSuccessRecord(qids[i], 128000, seqSkewed()))
		} else {
			recs2 = append(recs2, nrErrorRecord(qids[i], 128000, "http_4xx"))
		}
	}
	plan := nrPlan(qids, 128000)
	f1 := rawFile{digest: "sha256:aa", plan: plan, records: recs1}.build(t)
	f2 := rawFile{digest: "sha256:aa", plan: plan, records: recs2}.build(t)

	res, err := Run(f1, f2, map[string]float64{"numrandom": 0.1314}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Verdicts[0].Verdict; got != "inconclusive" {
		t.Fatalf("verdict = %s, want inconclusive", got)
	}
}

func TestRunOnetokenSevereTruncationTriggersCoverageGate(t *testing.T) {
	// 计划 9 道 onetoken 题（min_n=6），候选侧 8 题因 HTTP 400 样本不足，仅 1 题达标：
	// 不得凭单题 JSD=0 给出假性 pass，应判 1/9 < 67% -> inconclusive。
	qids := make([]string, 9)
	var recsA, recsB []map[string]any
	for i := 0; i < 9; i++ {
		qids[i] = fmt.Sprintf("ot.%02d", i+1)
		recsA = append(recsA, mkOnetokenRecords(qids[i], 0, "7")...)
		if i == 0 {
			recsB = append(recsB, mkOnetokenRecords(qids[i], 0, "7")...)
		} else {
			for r := 0; r < 2; r++ {
				recsB = append(recsB, otRecord(qids[i], 0, "7"))
			}
			for r := 0; r < 8; r++ {
				recsB = append(recsB, otRecord(qids[i], 0, "", map[string]any{
					"status": "error", "http_code": 400, "error_kind": "http_4xx",
				}))
			}
		}
	}
	plan := map[string]any{
		"suite_version": "v6",
		"probes": map[string]any{
			"onetoken": map[string]any{
				"probe_version":   "2",
				"repeats":         10,
				"min_n":           6,
				"cell_key":        []string{"question_id", "context_bucket"},
				"context_buckets": []int{0},
				"question_ids":    qids,
			},
		},
	}
	a := rawFile{digest: "sha256:aa", plan: plan, records: recsA}.build(t)
	b := rawFile{digest: "sha256:aa", plan: plan, records: recsB}.build(t)

	res, err := Run(a, b, map[string]float64{"onetoken": 0.15}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Verdicts[0].Verdict; got != "inconclusive" {
		t.Fatalf("verdict = %s, want inconclusive", got)
	}
}

func TestRunDualProtocolBaselineVsSingleProtocolCandidateNotPenalized(t *testing.T) {
	// 官方基线 A 同时采集了 openai-chat 与 anthropic-messages（8×2=16 cell），
	// 单协议中转候选 B 只跑 openai-chat 且 8/8 全部成功 -> 共有协议覆盖率 8/8=100%，应正常 pass。
	qids := make([]string, 8)
	var recsA, recsB []map[string]any
	for i := 0; i < 8; i++ {
		qids[i] = fmt.Sprintf("tk.%02d", i+1)
		recsA = append(recsA,
			tkRecord(qids[i], "openai-chat", 40+i),
			tkRecord(qids[i], "anthropic-messages", 50+i),
		)
		recsB = append(recsB, tkRecord(qids[i], "openai-chat", 40+i))
	}
	plan := map[string]any{
		"suite_version": "v6",
		"probes": map[string]any{
			"tokenizer": map[string]any{
				"probe_version":   "1",
				"repeats":         1,
				"min_n":           1,
				"cell_key":        []string{"question_id", "context_bucket", "protocol"},
				"context_buckets": []int{0},
				"question_ids":    qids,
			},
		},
	}
	a := rawFile{digest: "sha256:aa", plan: plan, records: recsA}.build(t)
	b := rawFile{digest: "sha256:aa", plan: plan, records: recsB}.build(t)

	res, err := Run(a, b, map[string]float64{"tokenizer": 0.01}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Verdicts[0].Verdict; got != "pass" {
		t.Fatalf("verdict = %s (note=%s), want pass", got, res.Verdicts[0].Note)
	}
}

func TestRunMutualParseFailuresExcludedFromExpectedCells(t *testing.T) {
	// kimi-k3 toolcall 真实场景：5 题中 tc.01 与 tc.04 在官方基线 A 与干净候选 B 上均因模型固有行为
	// 未发 tool_call（status=error, error_kind=parse），其余 3 题双侧全部成功 -> 有效可比覆盖率 3/3=100%，应 pass；
	// 但若候选 B 在其余 3 题中又有 2 题发生 http_4xx 失败（仅剩 1/3），则应判 inconclusive。
	qids := []string{"tc.01", "tc.02", "tc.03", "tc.04", "tc.05"}
	tcSuccess := func(q string) map[string]any {
		return map[string]any{
			"probe_id": "toolcall", "question_id": q, "context_bucket": 0,
			"protocol": "openai-chat", "transport_mode": "non_stream",
			"status":      "success",
			"observation": map[string]any{"tool": "get_weather", "args_valid": true, "parallel": false, "num_calls": 1},
		}
	}
	tcErr := func(q, kind string) map[string]any {
		return map[string]any{
			"probe_id": "toolcall", "question_id": q, "context_bucket": 0,
			"protocol": "openai-chat", "transport_mode": "non_stream",
			"status": "error", "error_kind": kind, "error_detail": kind,
		}
	}
	plan := map[string]any{
		"suite_version": "v6",
		"probes": map[string]any{
			"toolcall": map[string]any{
				"probe_version":   "1",
				"repeats":         1,
				"min_n":           1,
				"cell_key":        []string{"question_id", "context_bucket"},
				"context_buckets": []int{0},
				"question_ids":    qids,
			},
		},
	}

	var recsA, recsCleanB, recsBrokenB []map[string]any
	for _, q := range qids {
		if q == "tc.01" || q == "tc.04" {
			recsA = append(recsA, tcErr(q, "parse"))
			recsCleanB = append(recsCleanB, tcErr(q, "parse"))
			recsBrokenB = append(recsBrokenB, tcErr(q, "http_4xx"))
		} else {
			recsA = append(recsA, tcSuccess(q))
			recsCleanB = append(recsCleanB, tcSuccess(q))
			if q == "tc.02" {
				recsBrokenB = append(recsBrokenB, tcSuccess(q))
			} else {
				recsBrokenB = append(recsBrokenB, tcErr(q, "http_4xx"))
			}
		}
	}

	a := rawFile{digest: "sha256:aa", plan: plan, records: recsA}.build(t)
	cleanB := rawFile{digest: "sha256:aa", plan: plan, records: recsCleanB}.build(t)
	brokenB := rawFile{digest: "sha256:aa", plan: plan, records: recsBrokenB}.build(t)

	resClean, err := Run(a, cleanB, map[string]float64{"toolcall": 0.05}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := resClean.Verdicts[0].Verdict; got != "pass" {
		t.Fatalf("clean candidate verdict = %s (note=%s), want pass", got, resClean.Verdicts[0].Note)
	}

	resBroken, err := Run(a, brokenB, map[string]float64{"toolcall": 0.05}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := resBroken.Verdicts[0].Verdict; got != "inconclusive" {
		t.Fatalf("broken candidate verdict = %s, want inconclusive", got)
	}
}

func TestRunLegacyToolcallNoCallRecordsCompatFailsWhenToolsStripped(t *testing.T) {
	// 线上渠道 36 gemini-4-carbon 真实复现：官方基线 A 5/5 正常发起 tool_call，
	// 历史 rawdata B 5/5 因网页逆向丢弃 tools 落盘为 status=error, error_kind=parse,
	// error_detail="响应没有工具调用（模型未发起 tool call）"（含续跑重复落盘去重验证）。
	// 修复后应无缝映射为 __none__ 观测：5/5 配对成功，JSD=1.0 -> fail（不再退化成 inconclusive 漏判）。
	qids := []string{"tc.v1.001", "tc.v1.002", "tc.v1.003", "tc.v1.004", "tc.v1.005"}
	plan := map[string]any{
		"suite_version": "v6",
		"probes": map[string]any{
			"toolcall": map[string]any{
				"probe_version":   "1",
				"repeats":         1,
				"min_n":           1,
				"cell_key":        []string{"question_id", "context_bucket"},
				"context_buckets": []int{0},
				"question_ids":    qids,
			},
		},
	}
	var recsA, recsLegacyDroppedB, recsLegacyKimiA, recsLegacyKimiB []map[string]any
	for i, q := range qids {
		okRec := map[string]any{
			"probe_id": "toolcall", "question_id": q, "context_bucket": 0,
			"protocol": "openai-chat", "transport_mode": "non_stream", "repeat_index": 0,
			"status":      "success",
			"observation": map[string]any{"tool": "get_weather", "args_valid": true, "parallel": false, "num_calls": 1},
		}
		legacyNoCall := map[string]any{
			"probe_id": "toolcall", "question_id": q, "context_bucket": 0,
			"protocol": "openai-chat", "transport_mode": "non_stream", "repeat_index": 0,
			"status": "error", "http_code": 200, "error_kind": "parse",
			"error_detail": "响应没有工具调用（模型未发起 tool call）",
		}
		recsA = append(recsA, okRec)
		// 模拟 run_4eefe942453 续跑导致的同一逻辑请求两条相同 parse 记录：去重后仍只计 1 条观测
		recsLegacyDroppedB = append(recsLegacyDroppedB, legacyNoCall, legacyNoCall)

		if i < 2 {
			recsLegacyKimiA = append(recsLegacyKimiA, legacyNoCall)
			recsLegacyKimiB = append(recsLegacyKimiB, legacyNoCall)
		} else {
			recsLegacyKimiA = append(recsLegacyKimiA, okRec)
			recsLegacyKimiB = append(recsLegacyKimiB, okRec)
		}
	}

	a := rawFile{digest: "sha256:aa", plan: plan, records: recsA}.build(t)
	bDropped := rawFile{digest: "sha256:aa", plan: plan, records: recsLegacyDroppedB}.build(t)
	resDrop, err := Run(a, bDropped, map[string]float64{"toolcall": 0.05}, nil)
	if err != nil {
		t.Fatal(err)
	}
	vDrop := resDrop.Verdicts[0]
	if vDrop.Verdict != "fail" {
		t.Fatalf("channel 36 stripped-tools verdict = %s (note=%s), want fail", vDrop.Verdict, vDrop.Note)
	}
	if vDrop.Statistic == nil || *vDrop.Statistic != 1.0 {
		t.Errorf("statistic = %v, want 1.0", vDrop.Statistic)
	}
	if len(vDrop.Cells) != 5 || vDrop.Cells[0].NB != 1 {
		t.Errorf("cells = %d (NB0=%d), want 5 cells with deduplicated NB=1", len(vDrop.Cells), vDrop.Cells[0].NB)
	}

	// Kimi K3 历史存量对照：两侧在同 2 道题上均未发起 tool call，其余 3 题一致调用 -> 5/5 全部配对 JSD=0 -> pass
	kimiA := rawFile{digest: "sha256:aa", plan: plan, records: recsLegacyKimiA}.build(t)
	kimiB := rawFile{digest: "sha256:aa", plan: plan, records: recsLegacyKimiB}.build(t)
	resKimi, err := Run(kimiA, kimiB, map[string]float64{"toolcall": 0.05}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := resKimi.Verdicts[0].Verdict; got != "pass" {
		t.Fatalf("kimi mutual legacy no-call verdict = %s (note=%s), want pass", got, resKimi.Verdicts[0].Note)
	}
}

func TestRunMultiBucketEntireBucketHttpFailedRecordedInBuckets(t *testing.T) {
	// 双档位（0 与 128000）：B 侧在 128000 档全部 HTTP 400 失败（0 条成功配对），在 0 档全部成功。
	// compareBucketed 仍应在 Buckets 与 Warning 中记录 128000 为 inconclusive，整体按已判定的 0 档 rollup。
	qids := []string{"nr.01", "nr.02", "nr.03", "nr.04", "nr.05"}
	var recsA, recsB []map[string]any
	for i, q := range qids {
		recsA = append(recsA,
			nrSuccessRecord(q, 0, seqUniform(i)),
			nrSuccessRecord(q, 128000, seqUniform(i+10)),
		)
		recsB = append(recsB,
			nrSuccessRecord(q, 0, seqUniform(i)),
			nrErrorRecord(q, 128000, "http_4xx"),
		)
	}
	plan := nrPlan(qids, 0, 128000)
	a := rawFile{digest: "sha256:aa", plan: plan, records: recsA}.build(t)
	b := rawFile{digest: "sha256:aa", plan: plan, records: recsB}.build(t)

	res, err := Run(a, b, map[string]float64{"numrandom": 0.25}, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := res.Verdicts[0]
	if v.Verdict != "pass" {
		t.Fatalf("rollup verdict = %s, want pass", v.Verdict)
	}
	if len(v.Buckets) != 2 || v.Buckets[1].ContextBucket != 128000 || v.Buckets[1].Verdict != "inconclusive" {
		t.Fatalf("expected bucket 128000 inconclusive in Buckets, got: %+v", v.Buckets)
	}
	if !strings.Contains(v.Warning, "128000") {
		t.Errorf("expected Warning to mention bucket 128000, got: %s", v.Warning)
	}
}
