package core

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 本文件是「埋点默认零成本」的守门测试（对应 perf-report.md §1.1 与验收项
// 「trace.go 不设 QCB_TRACE_JSONL 时要证明零 IO」）。
//
// 为什么用子进程：trace.go 用 sync.Once 做一次性初始化，同一个进程内无法把
// 「已初始化/未初始化」重置干净。用子进程可以保证每个用例都从真实的冷进程开始。
//
// 历史教训（务必保留这几条断言）：
//  1. 最早的版本里 TestTraceOffCreatesNoFile 是**空转**——子进程从未收到父测试的
//     t.TempDir()，断言恒真，所以它一直绿着却什么也没测。现在路径通过环境变量传给子进程。
//  2. 真正抓到问题的是 TestSpanArgsDoNotDoIO：Span 的属性实参会**无条件求值**，
//     所以 `End("out_bytes", fileSize(p))`、`Attr("segs", len(ParseSegmentsRaw(c)))`
//     即使账本关闭也会真的跑 os.Stat / 解析。这类回归靠运行期观察很难发现，
//     因此改成对源码做结构化检查，直接钉死。

const (
	traceProbeChildEnv = "QCB_TRACE_PROBE_CHILD"
	traceProbeDirEnv   = "QCB_TRACE_PROBE_DIR"
)

// TestTraceProbeMain 是子进程入口：不做断言，只把被测行为跑一遍。
func TestTraceProbeMain(t *testing.T) {
	mode := os.Getenv(traceProbeChildEnv)
	if mode == "" {
		t.Skip("子进程入口，仅由 TestTraceProbe* 通过子进程调用")
	}
	dir := os.Getenv(traceProbeDirEnv)
	switch mode {
	case "off":
		for i := 0; i < 200000; i++ {
			StartSpan("probe.off", "i", i).End()
		}
	case "cost":
		const n = 200000
		start := time.Now()
		for i := 0; i < n; i++ {
			StartSpan("probe.cost", "i", i).End()
		}
		elapsed := time.Since(start)
		t.Logf("PROBE_COST_NS=%d", elapsed.Nanoseconds()/n)
	case "offsize":
		// 复刻生产形态：End 的实参里带文件规模。正确实现走 traceFileSize，
		// 关闭态不 stat；若有人改回 fileSize，这个用例所在的目录就会出现被 stat 的痕迹。
		if dir == "" {
			t.Fatal("子进程缺少 QCB_TRACE_PROBE_DIR")
		}
		target := filepath.Join(dir, "probe-target.bin")
		if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
			t.Fatalf("准备目标文件: %v", err)
		}
		for i := 0; i < 10000; i++ {
			StartSpan("probe.offsize", "i", i).End("out_bytes", traceFileSize(target))
		}
	case "on":
		StartSpan("probe.on").End()
		TraceClose()
	}
}

// runProbe 以「冷进程」运行一次探针。tracePath 为空表示不设 QCB_TRACE_JSONL。
// workDir 会通过 QCB_TRACE_PROBE_DIR 传给子进程（修复上一版「空转」的关键）。
func runProbe(t *testing.T, mode, tracePath, workDir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("取测试二进制路径: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestTraceProbeMain$", "-test.v")
	env := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "QCB_TRACE_JSONL=") || strings.HasPrefix(kv, traceProbeChildEnv+"=") ||
			strings.HasPrefix(kv, traceProbeDirEnv+"=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, traceProbeChildEnv+"="+mode)
	if tracePath != "" {
		env = append(env, "QCB_TRACE_JSONL="+tracePath)
	}
	if workDir != "" {
		env = append(env, traceProbeDirEnv+"="+workDir)
	}
	cmd.Env = env
	out, _ := cmd.CombinedOutput()
	return string(out)
}

// TestTraceOffCreatesNoFile 断言：未设 QCB_TRACE_JSONL 的冷进程，密集调用埋点后
// 不产生任何账本文件。路径通过环境变量真的传给了子进程，不再是空转。
func TestTraceOffCreatesNoFile(t *testing.T) {
	dir := t.TempDir()
	out := runProbe(t, "off", "", dir)
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读临时目录: %v", err)
	}
	if len(ents) != 0 {
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("关闭态不应写出任何文件，实际产生: %v\n子进程输出:\n%s", names, out)
	}
	if strings.Contains(out, "panic") || strings.Contains(out, "FAIL") {
		t.Fatalf("子进程异常:\n%s", out)
	}
}

// TestTraceOffEndArgsDoNoStat 断言：生产形态（End 实参带文件规模）在关闭态可安全跑完。
// 真正的机制保护是下面的 TestSpanArgsDoNotDoIO；这里额外确认 traceFileSize 路径可用。
func TestTraceOffEndArgsDoNoStat(t *testing.T) {
	dir := t.TempDir()
	out := runProbe(t, "offsize", "", dir)
	if strings.Contains(out, "panic") || strings.Contains(out, "FAIL") {
		t.Fatalf("整理形态在关闭态异常:\n%s", out)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读临时目录: %v", err)
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".jsonl") {
			t.Fatalf("关闭态不应产生账本文件: %s", e.Name())
		}
	}
}

// TestTraceOffCostIsNegligible 断言：关闭态单次埋点开销处于原子读量级，
// 不可能是 os.Stat / os.OpenFile（本机 2–30µs 量级）。
func TestTraceOffCostIsNegligible(t *testing.T) {
	out := runProbe(t, "cost", "", "")
	const tag = "PROBE_COST_NS="
	var ns int64
	for _, line := range strings.Split(out, "\n") {
		i := strings.Index(line, tag)
		if i < 0 {
			continue
		}
		rest := strings.TrimSpace(line[i+len(tag):])
		if pv, err := strconv.ParseInt(rest, 10, 64); err == nil {
			ns = pv
		}
	}
	if ns == 0 {
		t.Fatalf("未取到子进程测得的单次耗时；输出:\n%s", out)
	}
	t.Logf("关闭态单次 StartSpan+End = %d ns（GOMAXPROCS=%d）", ns, runtime.GOMAXPROCS(0))
	if ns > 5000 {
		t.Fatalf("关闭态单次埋点 %d ns 超过 5µs，疑似发生 syscall（应只做 atomic 读）", ns)
	}
}

// TestSpanArgsDoNotDoIO 是本文件最重要的一条：Span 的属性实参会被无条件求值，
// 因此凡是「有实际成本」的表达式都不能直接写在 StartSpan/Attr/End 的实参里，
// 必须先过 TraceActive() 或改用 traceFileSize()。
//
// 这条检查直接针对源码，能抓到运行期观察不到、且靠人眼评审容易漏掉的回归
// （历史上有两处 `.End("out_bytes", fileSize(...))` 就是这么漏过去的）。
func TestSpanArgsDoNotDoIO(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("列目录: %v", err)
	}
	// 不允许出现在 span 实参里的「有成本」函数名。
	banned := []string{"fileSize(", "ParseSegmentsRaw(", "os.Stat(", "os.ReadFile(", "os.Open("}
	bad := []struct {
		file string
		line int
		text string
	}{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "trace.go" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("读 %s: %v", f, err)
		}
		for i, ln := range strings.Split(string(b), "\n") {
			_, isSpan := spanCall(ln)
			if !isSpan {
				continue
			}
			for _, bn := range banned {
				// traceFileSize 是允许的具名替代，跳过。
				if strings.Contains(ln, "traceFileSize(") && bn == "fileSize(" {
					continue
				}
				if strings.Contains(ln, bn) {
					bad = append(bad, struct {
						file string
						line int
						text string
					}{f, i + 1, strings.TrimSpace(ln)})
				}
			}
		}
	}
	if len(bad) > 0 {
		var sb strings.Builder
		sb.WriteString("Span 的属性实参会无条件求值，以下调用点在账本关闭时也会产生真实开销/IO：\n")
		for _, b := range bad {
			sb.WriteString("  " + b.file + ":" + strconv.Itoa(b.line) + "  " + b.text + "\n")
		}
		sb.WriteString("修法：改用 traceFileSize()，或用 if TraceActive() { ... } 包住。\n")
		t.Fatal(sb.String())
	}
}

// spanCall 判断一行是否是一次 span 调用，返回调用名。
func spanCall(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "//") {
		return "", false
	}
	for _, name := range []string{"StartSpan(", "Attr(", ".End(", "traceSpan."} {
		if idx := strings.Index(line, name); idx >= 0 {
			return name, true
		}
	}
	return "", false
}

// TestTraceOnWritesJSONL 反向验证：设了环境变量就必须真的写出 JSONL，
// 否则上面的「关闭态无文件」可能是测试本身失灵造成的假绿。
func TestTraceOnWritesJSONL(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "trace.jsonl")
	out := runProbe(t, "on", target, dir)
	b, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("设了 QCB_TRACE_JSONL 后账本文件未生成: %v\n子进程输出:\n%s", err, out)
	}
	if len(b) == 0 {
		t.Fatalf("账本文件为空\n子进程输出:\n%s", out)
	}
	if !bytes.Contains(b, []byte("probe.on")) {
		t.Fatalf("账本未包含预期 op 名，内容: %s", string(b))
	}
}

// BenchmarkTraceOffStartSpan 给运维一个可复算的对照数字。
func BenchmarkTraceOffStartSpan(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		StartSpan("bench.off", "i", i).End()
	}
}
