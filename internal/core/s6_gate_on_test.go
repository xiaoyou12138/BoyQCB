package core

// S6 码率闸门：开启路径 + 回滚开关的行为测试（只在打了补丁的树上存在）。
//
// 合成语料（2 个候选块）：
//   块1 = 段1,2（seg0152.ts，EXTINF 30s）→ 块码率 160kbps（会被跳过）
//   块2 = 段3,4（seg0453.ts，EXTINF  2s）→ 块码率 2.78Mbps（必须解码）
// 参考码率 = 4 段 kbps 的中位 ≈ 15.8Mbps → k=0.8 阈值 12.6Mbps。
// 断言：跳过块 1、不解码它的段（零 GET）、scans/*.json 有 gate_skips、trace 有 range.gate，
// 且 QCB_RANGE_GATE=off / 站点未配置 / k 越界时闸门一律不生效（零 HEAD、无 gate 字段）。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type s6GateRun struct {
	rr     *RangeDetectResult
	head   int
	get    int
	gets   map[string]int
	trace  map[string]int
	scan   string
	result string
}

func s6RunGate(t *testing.T, siteK float64, env map[string]string) s6GateRun {
	t.Helper()
	root := s6Root(t)
	tpl := s6LoadTemplate(t, root)
	// 块级缩略帧缓存会额外发 HEAD 去探内容签名；本文件断言的是「闸门自己的 HEAD/GET 次数」，
	// 所以这里关掉它，保持计数口径与改动前一致。
	t.Setenv("QCB_RANGE_BLOCK_CACHE", "off")
	for k, v := range env {
		t.Setenv(k, v)
	}
	cnt := &s6ReqCounter{}
	gets := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cnt.add(r.Method, r.URL.Path)
		if r.Method == http.MethodGet {
			cnt.mu.Lock()
			gets[r.URL.Path]++
			cnt.mu.Unlock()
		}
		http.FileServer(http.Dir(filepath.Join(root, "benchdata", "srcA"))).ServeHTTP(w, r)
	}))
	defer srv.Close()

	// Dur 与文件长度脱钩，用来构造确定的块码率；两块用不同文件，便于按 URL 区分 GET。
	// 两个文件都是正片段（S0 多锚点模板不会命中），闸门开/关都不该产生 drop/trim。
	segs := []Segment{
		{Idx: 1, Dur: 30, Name: "seg0152.ts", Disc: true},
		{Idx: 2, Dur: 30, Name: "seg0152.ts"},
		{Idx: 3, Dur: 2, Name: "seg0453.ts", Disc: true},
		{Idx: 4, Dur: 2, Name: "seg0453.ts"},
	}
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "trace.jsonl")
	if err := TraceInit(tracePath); err != nil {
		t.Fatalf("TraceInit: %v", err)
	}
	cacheDir := filepath.Join(dir, "cache")
	p := &Parser{Client: srv.Client(), UA: "s6", Timeout: 60 * time.Second,
		Cache: &Cache{Dir: cacheDir, TTL: time.Hour}}
	site := &Site{ID: "s6", CacheSubdir: "s6", AdTemplates: []AdTemplate{tpl}, RangeGateK: siteK}
	p.Sites = []Site{*site}
	rr := p.detectRangeAds(segs, site, srv.URL+"/")
	p.saveRangeScanResult(site.CacheSubdir, "s6://link", "s6key", rr)
	TraceClose()

	traceOps := map[string]int{}
	if b, err := os.ReadFile(tracePath); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var rec struct {
				Op string `json:"op"`
			}
			if json.Unmarshal([]byte(line), &rec) == nil && rec.Op != "" {
				traceOps[rec.Op]++
			}
		}
	}
	scanBytes, _ := os.ReadFile(filepath.Join(cacheDir, "s6", "scans", "s6key.json"))
	resBytes, _ := json.Marshal(s6Normalize(rr))
	return s6GateRun{rr: rr, head: cnt.head, get: cnt.get, gets: gets, trace: traceOps,
		scan: string(scanBytes), result: string(resBytes)}
}

func TestS6GateSkipsLowBitrateBlock(t *testing.T) {
	run := s6RunGate(t, 0, map[string]string{"QCB_RANGE_GATE_K": "0.8", "QCB_RANGE_GATE": ""})
	if run.rr == nil || len(run.rr.GateSkips) != 1 {
		t.Fatalf("期望跳过 1 个块，实际 %+v", run.rr)
	}
	sk := run.rr.GateSkips[0]
	if sk.From != 1 || sk.To != 2 || sk.Segs != 2 {
		t.Fatalf("跳过的块不对: %+v", sk)
	}
	if sk.KBPS < 150000 || sk.KBPS > 170000 {
		t.Fatalf("块1 码率应约 160kbps，实际 %.1f", sk.KBPS)
	}
	if run.gets["/seg0152.ts"] != 0 {
		t.Fatalf("被跳过的块不应该有 GET: %v", run.gets)
	}
	if run.gets["/seg0453.ts"] != 2 {
		t.Fatalf("未跳过的块应抓 2 个段: %v", run.gets)
	}
	if run.head != 6 { // 4 段参考采样 + 块1/块2 各 1 段探测
		t.Fatalf("HEAD 次数应为 6，实际 %d", run.head)
	}
	if run.trace["range.gate"] != 1 || run.trace["range.gate.probe"] != 6 {
		t.Fatalf("trace 缺少闸门 span: %v", run.trace)
	}
	if run.rr.Gate == nil || run.rr.Gate.Skipped != 1 || run.rr.Gate.RefKBPS < 1e6 {
		t.Fatalf("Gate 摘要不对: %+v", run.rr.Gate)
	}
	if !strings.Contains(run.scan, `"gate_skips":[{"from":1,"to":2`) {
		t.Fatalf("scans/*.json 缺少 gate_skips: %s", run.scan)
	}
	if !strings.Contains(run.scan, `"blocks_skipped":1`) || !strings.Contains(run.scan, `"ref_kbps":`) {
		t.Fatalf("scans/*.json gate 摘要不完整: %s", run.scan)
	}
	// 闸门只影响「要不要解码」，不产生任何 drop/trim 判定。
	if !strings.Contains(run.result, `"drops":[]`) || strings.Contains(run.result, `"range_hits":[{`) {
		t.Fatalf("闸门不应产生判定: %s", run.result)
	}
}

func TestS6GateSiteConfigEnables(t *testing.T) {
	run := s6RunGate(t, 0.8, map[string]string{"QCB_RANGE_GATE": "", "QCB_RANGE_GATE_K": ""})
	if run.rr == nil || len(run.rr.GateSkips) != 1 {
		t.Fatalf("站点配置 range_gate_k=0.8 应启用闸门: %+v", run.rr)
	}
}

func TestS6GateRollbackSwitch(t *testing.T) {
	run := s6RunGate(t, 0.8, map[string]string{"QCB_RANGE_GATE": "off", "QCB_RANGE_GATE_K": "0.8"})
	if run.rr != nil {
		t.Fatalf("QCB_RANGE_GATE=off 必须完全关闭闸门: %+v", run.rr)
	}
	if run.head != 0 {
		t.Fatalf("回滚后必须零 HEAD，实际 %d", run.head)
	}
	if run.get != 4 {
		t.Fatalf("回滚后必须照旧解码 4 段，实际 GET=%d", run.get)
	}
	if strings.Contains(run.scan, "gate") {
		t.Fatalf("回滚后扫描记录不应出现 gate 字段: %s", run.scan)
	}
	for op := range run.trace {
		if strings.HasPrefix(op, "range.gate") {
			t.Fatalf("回滚后不应有 %s span", op)
		}
	}
}

func TestS6GateKOutOfRangeIgnored(t *testing.T) {
	for _, k := range []string{"0.3", "1.0", "abc"} {
		run := s6RunGate(t, 0, map[string]string{"QCB_RANGE_GATE": "", "QCB_RANGE_GATE_K": k})
		if run.head != 0 || run.rr != nil {
			t.Fatalf("k=%s 越界必须当作关闭（head=%d rr=%+v）", k, run.head, run.rr)
		}
	}
	siteRun := s6RunGate(t, 1.2, map[string]string{"QCB_RANGE_GATE": "", "QCB_RANGE_GATE_K": ""})
	if siteRun.head != 0 || siteRun.rr != nil {
		t.Fatalf("站点 k=1.2 越界必须当作关闭（head=%d）", siteRun.head)
	}
}
