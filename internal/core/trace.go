package core

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 分段计时账本（性能测量专用，默认完全关闭）。
//
// 设计约束：
//   - 默认零行为变化：未设置 QCB_TRACE_JSONL 时 StartSpan 立即返回 nil，
//     Span.End() 对 nil 安全，调用点只多一次 atomic 读取；
//   - 只写文件，不改请求结果；不引入任何第三方依赖；
//   - 记录为 JSON Lines，每行一个 span：
//     {"t":<unix nano>,"tr":"<trace id>","op":"readRangeBlock.fetch","dur_us":12345,"a":{...}}
//
// 该文件属于「现有链路的可观测性」，测量脚本（internal/core/bench_*_test.go）
// 只在测试进程里打开始能生效，线上进程不设置环境变量就不会产生任何 IO。

var (
	traceMu    sync.Mutex
	traceFile  *os.File
	traceEnc   *json.Encoder
	traceOnce  sync.Once
	traceOff   atomic.Bool // true = 已确认未启用，避免重复 init
	traceReady atomic.Bool
	traceCur   atomic.Value // string：当前 trace id（由测量驱动设置）
)

// TraceInit 显式打开账本文件（测试驱动使用）。
func TraceInit(path string) error {
	traceMu.Lock()
	defer traceMu.Unlock()
	if traceFile != nil {
		_ = traceFile.Close()
		traceFile = nil
		traceEnc = nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	traceFile = f
	traceEnc = json.NewEncoder(f)
	traceReady.Store(true)
	traceOff.Store(false)
	return nil
}

// TraceClose 关闭并落盘。
func TraceClose() {
	traceMu.Lock()
	defer traceMu.Unlock()
	if traceFile != nil {
		_ = traceFile.Sync()
		_ = traceFile.Close()
	}
	traceFile = nil
	traceEnc = nil
	traceReady.Store(false)
}

// TraceActive 账本是否已打开。
func TraceActive() bool { return traceReady.Load() }

// TraceSetTrace 设置当前 trace id（一次 /api/clean 或一次基准运行），
// 便于把同一轮的 span 归并。
func TraceSetTrace(id string) { traceCur.Store(id) }

// traceField 是 span 的附加属性（扁平 key/value，避免嵌套结构）。
type traceField struct {
	K string
	V any
}

// TraceSpan 一段被计时的代码区间；未启用时为 nil。
type TraceSpan struct {
	op    string
	start time.Time
	tr    string
	attrs []traceField
}

// StartSpan 开始一段计时。kv 为附加属性（key, value 交替）。
func StartSpan(op string, kv ...any) *TraceSpan {
	if !traceReady.Load() {
		traceOnce.Do(func() {
			p := strings.TrimSpace(os.Getenv("QCB_TRACE_JSONL"))
			if p == "" {
				traceOff.Store(true)
				return
			}
			_ = TraceInit(p)
		})
		if !traceReady.Load() {
			return nil
		}
	}
	tr, _ := traceCur.Load().(string)
	s := &TraceSpan{op: op, start: time.Now(), tr: tr}
	if len(kv) > 0 {
		s.attrs = make([]traceField, 0, len(kv)/2)
		for i := 0; i+1 < len(kv); i += 2 {
			k, ok := kv[i].(string)
			if !ok {
				continue
			}
			s.attrs = append(s.attrs, traceField{K: k, V: kv[i+1]})
		}
	}
	return s
}

// Attr 追加属性（可多次）。
func (s *TraceSpan) Attr(k string, v any) *TraceSpan {
	if s == nil {
		return s
	}
	s.attrs = append(s.attrs, traceField{K: k, V: v})
	return s
}

// End 结束计时并写一行账本。extra 为补充属性（key, value 交替）。
func (s *TraceSpan) End(extra ...any) {
	if s == nil {
		return
	}
	rec := map[string]any{
		"t":      s.start.UnixNano(),
		"op":     s.op,
		"dur_us": time.Since(s.start).Microseconds(),
	}
	if s.tr != "" {
		rec["tr"] = s.tr
	}
	if n := len(s.attrs) + len(extra)/2; n > 0 {
		a := make(map[string]any, n)
		for _, f := range s.attrs {
			a[f.K] = f.V
		}
		for i := 0; i+1 < len(extra); i += 2 {
			if k, ok := extra[i].(string); ok {
				a[k] = extra[i+1]
			}
		}
		rec["a"] = a
	}
	traceMu.Lock()
	if traceEnc != nil {
		_ = traceEnc.Encode(rec)
	}
	traceMu.Unlock()
}

// TraceCount 把当前值作为属性写入，用于统计（如字节数、帧数）。
func TraceDur(start time.Time) int64 { return time.Since(start).Microseconds() }

// traceID 生成一个递增的运行号，便于区分重复基准轮次。
var traceSeq atomic.Int64

// TraceNextID 生成 "run-<n>-<nanos>" 形式的 trace id。
func TraceNextID(prefix string) string {
	n := traceSeq.Add(1)
	return prefix + "-" + strconv.FormatInt(n, 10) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
}

// errStr 把 error 变成长度受控的账本属性，nil 时为空串。
func errStr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// fileSize 返回文件字节数（失败为 0），供解码类 span 标注输入规模。
func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// traceFileSize 是 fileSize 的「关闭态零 IO」版本。
//
// 为什么需要它：Span 的属性参数会在 StartSpan 被调用**之前**求值，所以
// StartSpan("...", "file_bytes", fileSize(path)) 即使账本未开启，也仍会执行
// os.Stat —— 那是关闭态下的真实 IO，违反「未设置 QCB_TRACE_JSONL 时零 IO」。
// 所有把文件规模作为属性的调用点都必须改用它。
func traceFileSize(path string) int64 {
	if !traceReady.Load() {
		return 0
	}
	return fileSize(path)
}
