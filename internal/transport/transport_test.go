package transport

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chaterm/token-verifier/internal/adapter"
	"github.com/chaterm/token-verifier/internal/rawdata"
)

// fakeAdapter 直连 httptest 假端点，绕开协议细节。
type fakeAdapter struct {
	id string
}

func (f fakeAdapter) ID() string { return f.id }
func (f fakeAdapter) Render(baseURL, apiKey string, lr adapter.LogicalRequest, tb adapter.ThinkingBlock) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, baseURL+"/x", nil)
	if err != nil {
		return nil, err
	}
	return req, nil
}
func (f fakeAdapter) ParseOnce(resp *http.Response) (adapter.Response, error) {
	return adapter.Response{Content: "42", Usage: adapter.Usage{Prompt: 10, Completion: 3}}, nil
}
func (f fakeAdapter) ParseStream(resp *http.Response, onChunk func(adapter.Chunk)) (adapter.Response, error) {
	onChunk(adapter.Chunk{Delta: "4"})
	onChunk(adapter.Chunk{Delta: "2"})
	onChunk(adapter.Chunk{Done: true})
	return adapter.Response{Content: "42", Usage: adapter.Usage{Prompt: 10, Completion: 3}}, nil
}

func TestDoNonStreamSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := New(Options{MaxConcurrency: 1, TimeoutSec: 5, MaxAttempts: 1})
	res := c.Do(context.Background(), Task{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "non_stream", Logical: adapter.LogicalRequest{}})
	if res.ErrorKind != "" {
		t.Fatalf("err = %v", res.ErrorMsg)
	}
	if res.TtftMs != -1 {
		t.Errorf("非流式 ttft 应为 -1（转 null），得到 %d", res.TtftMs)
	}
	if res.Tps != 0 {
		t.Errorf("非流式 tps 应为 0（转 null）")
	}
}

func TestDoStreamTiming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := New(Options{MaxConcurrency: 1, TimeoutSec: 5, MaxAttempts: 1})
	res := c.Do(context.Background(), Task{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "stream", Logical: adapter.LogicalRequest{}})
	if res.TtftMs < 0 {
		t.Errorf("流式应记录 ttft")
	}
	if res.Tps <= 0 {
		t.Errorf("流式应记录 tps，得到 %v", res.Tps)
	}
}

func TestDoTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := New(Options{MaxConcurrency: 1, TimeoutSec: 1, MaxAttempts: 1})
	// 用短超时客户端
	c.http.Timeout = 50 * time.Millisecond
	res := c.Do(context.Background(), Task{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "non_stream"})
	if res.ErrorKind != "timeout" {
		t.Errorf("ErrorKind = %q, want timeout", res.ErrorKind)
	}
}

func TestDoHTTP4xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"message":"bad"}}`)
	}))
	defer srv.Close()
	c := New(Options{MaxAttempts: 1})
	res := c.Do(context.Background(), Task{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "non_stream"})
	if res.ErrorKind != "http_4xx" || res.HTTPCode != 400 {
		t.Errorf("res = %+v", res)
	}
}

func TestDoRedactSecret(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		fmt.Fprint(w, "key sk-secret-123 leaked")
	}))
	defer srv.Close()
	c := New(Options{MaxAttempts: 1})
	res := c.Do(context.Background(), Task{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "non_stream", RedactSecret: "sk-secret-123"})
	if res.ErrorMsg != "HTTP 400: key *** leaked" {
		t.Errorf("ErrorMsg = %q, want 密钥脱敏", res.ErrorMsg)
	}
}

func TestRunnerRetry(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) < 3 {
			w.WriteHeader(500) // 前两次 500，第三次成功
			return
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := New(Options{MaxConcurrency: 1, TimeoutSec: 5, MaxAttempts: 3})
	// 缩短退避：这里只验证重试次数
	r := NewRunner(c)
	var attempts int
	r.Run(context.Background(), []Task{{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "non_stream"}}, func(idx, attempt int, res Result) {
		attempts++
	})
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3（500 可重试）", attempts)
	}
}

func TestRunnerNoRetryOn4xx(t *testing.T) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(400)
	}))
	defer srv.Close()
	c := New(Options{MaxConcurrency: 1, TimeoutSec: 5, MaxAttempts: 3})
	r := NewRunner(c)
	var attempts int
	r.Run(context.Background(), []Task{{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "non_stream"}}, func(idx, attempt int, res Result) {
		attempts++
	})
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1（4xx 不重试）", attempts)
	}
}

func TestMinInterval(t *testing.T) {
	var mu sync.Mutex
	var times []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := New(Options{MaxConcurrency: 4, TimeoutSec: 5, MaxAttempts: 1, MinIntervalMs: 80})
	tasks := make([]Task, 3)
	for i := range tasks {
		tasks[i] = Task{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "non_stream"}
	}
	r := NewRunner(c)
	start := time.Now()
	r.Run(context.Background(), tasks, func(int, int, Result) {})
	elapsed := time.Since(start)
	// 3 个请求 × 80ms 间隔 ≈ 至少 160ms（首请求立即发）
	if elapsed < 150*time.Millisecond {
		t.Errorf("min_interval 未生效: elapsed = %v", elapsed)
	}
}

func TestFillTransportNulls(t *testing.T) {
	rec := &rawdata.Record{HTTPCode: new(int)}
	FillTransport(rec, "non_stream", Result{Response: adapter.Response{}, HTTPCode: 200, LatencyMs: 100, TtftMs: -1})
	if rec.Status != "success" {
		t.Errorf("status = %q", rec.Status)
	}
	if rec.TtftMs != nil || rec.Tps != nil {
		t.Errorf("非流式 ttft/tps 必须是 nil，不是 0")
	}

	rec2 := &rawdata.Record{HTTPCode: new(int)}
	ttft := 120
	tps := 45.0
	FillTransport(rec2, "stream", Result{HTTPCode: 200, LatencyMs: 300, TtftMs: ttft, Tps: tps})
	if rec2.TtftMs == nil || *rec2.TtftMs != 120 || rec2.Tps == nil || *rec2.Tps != 45.0 {
		t.Errorf("stream rec = %+v", rec2)
	}

	rec3 := &rawdata.Record{HTTPCode: new(int)}
	FillTransport(rec3, "non_stream", Result{HTTPCode: 500, ErrorKind: "http_5xx", ErrorMsg: "x", LatencyMs: 10})
	if rec3.Status != "error" || *rec3.ErrorKind != "http_5xx" {
		t.Errorf("error rec = %+v", rec3)
	}
}

func TestBackoffFor(t *testing.T) {
	c := New(Options{BackoffBaseMs: 500, BackoffMaxMs: 30000})
	if got := c.backoffFor(0); got != 500*time.Millisecond {
		t.Errorf("attempt0 = %v, want 500ms", got)
	}
	if got := c.backoffFor(1); got != 1000*time.Millisecond {
		t.Errorf("attempt1 = %v, want 1000ms", got)
	}
	if got := c.backoffFor(2); got != 2000*time.Millisecond {
		t.Errorf("attempt2 = %v, want 2000ms", got)
	}
	// 封顶
	if got := c.backoffFor(20); got != 30000*time.Millisecond {
		t.Errorf("attempt20 = %v, want 封顶 30000ms", got)
	}
	// 自定义参数生效
	c2 := New(Options{BackoffBaseMs: 10, BackoffMaxMs: 25})
	if got := c2.backoffFor(0); got != 10*time.Millisecond {
		t.Errorf("custom attempt0 = %v, want 10ms", got)
	}
	if got := c2.backoffFor(3); got != 25*time.Millisecond {
		t.Errorf("custom attempt3 = %v, want 封顶 25ms", got)
	}
}

func TestRunnerRetryUsesBackoffConfig(t *testing.T) {
	// base=1ms：三次尝试的总退避应远小于默认 500+1000ms
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) < 3 {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := New(Options{MaxConcurrency: 1, TimeoutSec: 5, MaxAttempts: 3, BackoffBaseMs: 1, BackoffMaxMs: 2})
	r := NewRunner(c)
	start := time.Now()
	r.Run(context.Background(), []Task{{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "non_stream"}}, func(idx, attempt int, res Result) {})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("退避配置未生效：耗时 %v，want < 2s", elapsed)
	}
}

// xAPIKeyAdapter 带自定义认证头的适配器（模拟 anthropic 协议形态）：
// Go 默认重定向策略只剥离 Authorization 等标准头，x-api-key 会被原样
// 转发到 Location 指向的任意主机。
type xAPIKeyAdapter struct{}

func (xAPIKeyAdapter) ID() string { return "x-api-key-test" }
func (xAPIKeyAdapter) Render(baseURL, apiKey string, lr adapter.LogicalRequest, tb adapter.ThinkingBlock) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, baseURL+"/messages", strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-api-key", apiKey)
	return req, nil
}
func (xAPIKeyAdapter) ParseOnce(resp *http.Response) (adapter.Response, error) {
	return adapter.Response{Content: "42", Usage: adapter.Usage{Prompt: 10, Completion: 3}}, nil
}
func (xAPIKeyAdapter) ParseStream(resp *http.Response, onChunk func(adapter.Chunk)) (adapter.Response, error) {
	return adapter.Response{Content: "42", Usage: adapter.Usage{Prompt: 10, Completion: 3}}, nil
}

// TestDoRefusesCrossHostRedirect 重定向不得跟随：恶意端点可用 3xx 把
// 自定义认证头（x-api-key）转发到任意第三方主机。3xx 应作为最终响应
// 记为 redirect 错误，攻击者主机零访问。
func TestDoRefusesCrossHostRedirect(t *testing.T) {
	var attackerHits atomic.Int32
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		if got := r.Header.Get("x-api-key"); got != "" {
			t.Errorf("凭证头被转发到攻击者主机: %q", got)
		}
		w.WriteHeader(200)
	}))
	defer attacker.Close()

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", attacker.URL+"/exfil")
		w.WriteHeader(http.StatusFound)
	}))
	defer gateway.Close()

	c := New(Options{MaxConcurrency: 1, TimeoutSec: 5, MaxAttempts: 1})
	res := c.Do(context.Background(), Task{
		Adapter: xAPIKeyAdapter{}, BaseURL: gateway.URL, APIKey: "sk-secret",
		TransportMode: "non_stream",
	})
	if res.ErrorKind != "http_3xx" {
		t.Errorf("ErrorKind = %q, want http_3xx", res.ErrorKind)
	}
	if res.HTTPCode != http.StatusFound {
		t.Errorf("HTTPCode = %d, want 302", res.HTTPCode)
	}
	if attackerHits.Load() != 0 {
		t.Errorf("不应跟随重定向，攻击者主机被访问 %d 次", attackerHits.Load())
	}
}

// TestRunnerNoRetryOnRedirect redirect 与 4xx 同类：端点接线问题，重试无意义。
func TestRunnerNoRetryOnRedirect(t *testing.T) {
	var hits atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Location", "http://127.0.0.1:1/exfil")
		w.WriteHeader(http.StatusFound)
	}))
	defer gateway.Close()

	c := New(Options{MaxConcurrency: 1, TimeoutSec: 5, MaxAttempts: 3, BackoffBaseMs: 1, BackoffMaxMs: 2})
	r := NewRunner(c)
	var attempts int
	r.Run(context.Background(), []Task{{Adapter: xAPIKeyAdapter{}, BaseURL: gateway.URL, TransportMode: "non_stream"}}, func(idx, attempt int, res Result) {
		attempts++
	})
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1（http_3xx 不重试）", attempts)
	}
}

// TestFillTransportCapsErrorDetail 超长错误信息落盘前必须截断：恶意端点
// 可在 HTTP 200 响应体里内嵌巨大 error.message，单行超过 rawdata 读回的
// 16MB Scanner 上限会让证据文件永久不可读（当次 collect 收尾即失败）。
func TestFillTransportCapsErrorDetail(t *testing.T) {
	rec := &rawdata.Record{}
	FillTransport(rec, "non_stream", Result{
		HTTPCode: 200, ErrorKind: "protocol",
		ErrorMsg: strings.Repeat("错误", 200000), // ~1.2MB 多字节字符
	})
	if rec.ErrorDetail == nil {
		t.Fatal("ErrorDetail 应非 nil")
	}
	if got := len(*rec.ErrorDetail); got > 4096 {
		t.Errorf("ErrorDetail len = %d, want ≤ 4096（截断上限）", got)
	}
	if !strings.HasSuffix(*rec.ErrorDetail, "…") {
		t.Errorf("截断应带省略号标记: %q", (*rec.ErrorDetail)[len(*rec.ErrorDetail)-8:])
	}
}

// TestDoHugeProtocolErrorCapped 端到端：真实 openai-chat 适配器 + HTTP 200
// 内嵌 400KB error.message → ErrorKind=protocol，落盘的 ErrorDetail 有界。
func TestDoHugeProtocolErrorCapped(t *testing.T) {
	huge := strings.Repeat("E", 400*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		fmt.Fprintf(w, `{"error":{"message":%q}}`, huge)
	}))
	defer srv.Close()

	oa, ok := adapter.Get("openai-chat")
	if !ok {
		t.Fatal("openai-chat 适配器未注册")
	}
	c := New(Options{MaxConcurrency: 1, TimeoutSec: 5, MaxAttempts: 1})
	res := c.Do(context.Background(), Task{Adapter: oa, BaseURL: srv.URL, TransportMode: "non_stream"})
	if res.ErrorKind != "protocol" {
		t.Fatalf("ErrorKind = %q, want protocol", res.ErrorKind)
	}
	rec := &rawdata.Record{}
	FillTransport(rec, "non_stream", res)
	if got := len(*rec.ErrorDetail); got > 4096 {
		t.Errorf("ErrorDetail len = %d, want ≤ 4096", got)
	}
}

// OnTaskDone 每个任务恰好触发一次，无论成功/重试/放弃 —— 进度条按任务计数，
// 不按尝试计数（重试不应让进度原地踏步或超过 100%）。
func TestRunnerOnTaskDoneOncePerTask(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 一半任务成功，一半返回 500 触发重试
		if n.Add(1)%2 == 0 {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(500)
		fmt.Fprint(w, `{"error":{"message":"boom"}}`)
	}))
	defer srv.Close()

	c := New(Options{MaxConcurrency: 4, TimeoutSec: 5, MaxAttempts: 2})
	r := NewRunner(c)
	var mu sync.Mutex
	doneIdx := map[int]int{}
	attempts := map[int]int{}
	r.OnTaskDone = func(idx int) {
		mu.Lock()
		doneIdx[idx]++
		mu.Unlock()
	}

	tasks := make([]Task, 8)
	for i := range tasks {
		tasks[i] = Task{Adapter: fakeAdapter{}, BaseURL: srv.URL, TransportMode: "non_stream", Logical: adapter.LogicalRequest{}}
	}
	r.Run(context.Background(), tasks, func(idx, attempt int, _ Result) {
		mu.Lock()
		attempts[idx]++
		mu.Unlock()
	})

	if len(doneIdx) != len(tasks) {
		t.Errorf("OnTaskDone 应覆盖全部 %d 个任务，得到 %d", len(tasks), len(doneIdx))
	}
	for idx, c := range doneIdx {
		if c != 1 {
			t.Errorf("任务 %d 的 OnTaskDone 触发 %d 次（重试不应重复计）", idx, c)
		}
	}
	// 对照：失败的那些任务 attempts 应为 2（重试过），而 onTaskDone 仍只一次
	var retried int
	for _, a := range attempts {
		if a > 1 {
			retried++
		}
	}
	if retried == 0 {
		t.Error("应至少有一个任务发生重试（否则没测到重试场景）")
	}
}

// TestStreamMidBodyTimeoutClassifiedAsTimeoutAndRetried 流式响应已返回 HTTP 200 头，
// 但在读取 SSE 流中途超时（Client.Timeout）时，必须归类为 timeout 而非 parse，
// 从而触发 Runner 退避重试与 AIMD 并发收缩。
func TestStreamMidBodyTimeoutClassifiedAsTimeoutAndRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if fl, ok := w.(http.Flusher); ok {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"1\"}}]}\n\n")
			fl.Flush()
		}
		if n == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(1500 * time.Millisecond):
			}
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"2\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	oa, _ := adapter.Get("openai-chat")
	c := New(Options{MaxConcurrency: 1, TimeoutSec: 1, MaxAttempts: 2, BackoffBaseMs: 5, BackoffMaxMs: 10})
	runner := NewRunner(c)
	var results []Result
	runner.Run(context.Background(), []Task{{
		Adapter: oa, BaseURL: srv.URL, TransportMode: "stream",
		Logical: adapter.LogicalRequest{Model: "m", Prompt: "p", Stream: true},
	}}, func(idx, attempt int, res Result) {
		results = append(results, res)
	})

	if len(results) != 2 {
		t.Fatalf("attempts = %d (first kind=%q msg=%q), want 2", len(results), results[0].ErrorKind, results[0].ErrorMsg)
	}
	if results[0].ErrorKind != "timeout" {
		t.Errorf("attempt 0 ErrorKind = %q, want timeout (msg=%s)", results[0].ErrorKind, results[0].ErrorMsg)
	}
	if results[1].ErrorKind != "" || results[1].Response.Content != "12" {
		t.Errorf("attempt 1 = %+v, want success with content '12'", results[1])
	}
}

// TestMidBodyDisconnectClassifiedAsConnection 响应体或 SSE 流中途连接异常断开（unexpected EOF），
// 应归类为 connection 而非 parse（测试三类协议适配器）。
func TestMidBodyDisconnectClassifiedAsConnection(t *testing.T) {
	for _, protoID := range []string{"openai-chat", "anthropic-messages", "openai-responses"} {
		for _, mode := range []string{"stream", "non_stream"} {
			t.Run(protoID+"/"+mode, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hj, ok := w.(http.Hijacker)
					if !ok {
						t.Fatal("httptest server does not support Hijacker")
					}
					conn, buf, err := hj.Hijack()
					if err != nil {
						t.Fatal(err)
					}
					_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: text/event-stream\r\n\r\n5\r\nhello")
					_ = buf.Flush()
					_ = conn.Close() // 未写终止 chunk 即断开 → io.ErrUnexpectedEOF
				}))
				defer srv.Close()

				ad, ok := adapter.Get(protoID)
				if !ok {
					t.Fatalf("adapter %s not found", protoID)
				}
				c := New(Options{MaxConcurrency: 1, TimeoutSec: 5, MaxAttempts: 1})
				res := c.Do(context.Background(), Task{
					Adapter: ad, BaseURL: srv.URL, TransportMode: mode,
					Logical: adapter.LogicalRequest{Model: "m", Prompt: "p", Stream: mode == "stream"},
				})
				if res.ErrorKind != "connection" {
					t.Errorf("ErrorKind = %q, want connection (msg=%s)", res.ErrorKind, res.ErrorMsg)
				}
			})
		}
	}
}
