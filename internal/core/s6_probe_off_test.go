package core

// S6 码率闸门：关闭路径的逐字节一致性夹具。
// 同一个测试文件同时存在于「打补丁前」与「打补丁后」两棵树：
//   - 打补丁前：产出 baseline；
//   - 打补丁后（闸门关闭）：产出 patched_off；
//   - 两者 diff 必须为空（结果字段 + scans/*.json 字节 + HTTP 请求计数）。
// 数据：benchdata/srcA 的 3 个候选块（16 段）+ 已学模板 template_filmA.json。
// 用法：
//   QCB_S6_ROOT=<仓库根> QCB_S6_OUT=<输出文件> go test ./internal/core -run TestS6OffGolden -v

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type s6ReqCounter struct {
	mu    sync.Mutex
	head  int
	get   int
	byKey map[string]int
}

func (c *s6ReqCounter) add(kind, path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if kind == http.MethodHead {
		c.head++
	} else {
		c.get++
	}
	if c.byKey == nil {
		c.byKey = map[string]int{}
	}
	c.byKey[kind+" "+path]++
}

func s6Root(t *testing.T) string {
	root := os.Getenv("QCB_S6_ROOT")
	if root == "" {
		root, _ = os.Getwd()
		root = filepath.Dir(filepath.Dir(root))
	}
	if _, err := os.Stat(filepath.Join(root, "benchdata", "srcA")); err != nil {
		t.Skipf("benchdata 不存在: %v", err)
	}
	return root
}

func s6LoadTemplate(t *testing.T, root string) AdTemplate {
	b, err := os.ReadFile(filepath.Join(root, "docs", "range-clean", "bench", "ledger", "template_filmA.json"))
	if err != nil {
		t.Skipf("模板文件不存在: %v", err)
	}
	var tpl AdTemplate
	if err := json.Unmarshal(b, &tpl); err != nil {
		t.Fatalf("模板解析失败: %v", err)
	}
	return tpl
}

// s6ASegs 返回片源 A 的 3 个候选块（段号 150-151 / 450-452 / 572-582），块首带 DISC。
func s6ASegs(t *testing.T, root string) []Segment {
	b, err := os.ReadFile(filepath.Join(root, "benchdata", "srcA", "corpus.json"))
	if err != nil {
		t.Fatalf("corpus 读取失败: %v", err)
	}
	var corpus struct {
		Segs []struct {
			Idx int     `json:"idx"`
			Dur float64 `json:"dur"`
		} `json:"segs"`
	}
	if err := json.Unmarshal(b, &corpus); err != nil {
		t.Fatalf("corpus 解析失败: %v", err)
	}
	dur := map[int]float64{}
	for _, s := range corpus.Segs {
		dur[s.Idx] = s.Dur
	}
	var out []Segment
	add := func(idx int, blockStart bool) {
		name := fmt.Sprintf("seg%04d.ts", idx)
		if _, err := os.Stat(filepath.Join(root, "benchdata", "srcA", name)); err != nil {
			t.Fatalf("缺少 %s: %v", name, err)
		}
		out = append(out, Segment{Idx: idx, Dur: dur[idx], Name: name, Disc: blockStart})
	}
	for _, idx := range []int{150, 151} {
		add(idx, idx == 150)
	}
	for _, idx := range []int{450, 451, 452} {
		add(idx, idx == 450)
	}
	for idx := 572; idx <= 582; idx++ {
		add(idx, idx == 572)
	}
	return out
}

// s6Normalized 只保留 abb084e 就有的结果字段，按固定顺序序列化。
type s6Normalized struct {
	Trims         []SegmentTrim  `json:"trims"`
	Drops         []int          `json:"drops"`
	RangeHits     []SegmentRange `json:"range_hits"`
	TemplateIDs   []string       `json:"template_ids"`
	BlockSegments []int          `json:"block_segments"`
	FallbackDrops []int          `json:"fallback_drops"`
	Errors        []string       `json:"errors"`
}

func s6Normalize(rr *RangeDetectResult) s6Normalized {
	out := s6Normalized{Drops: []int{}, RangeHits: []SegmentRange{}, TemplateIDs: []string{},
		BlockSegments: []int{}, FallbackDrops: []int{}, Errors: []string{}}
	if rr == nil {
		return out
	}
	keys := make([]int, 0, len(rr.Trims))
	for k := range rr.Trims {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		out.Trims = append(out.Trims, rr.Trims[k])
	}
	if rr.Drops != nil {
		out.Drops = rr.Drops
	}
	if rr.RangeHits != nil {
		out.RangeHits = rr.RangeHits
	}
	if rr.TemplateIDs != nil {
		out.TemplateIDs = rr.TemplateIDs
	}
	if rr.BlockSegments != nil {
		out.BlockSegments = rr.BlockSegments
	}
	if rr.FallbackDrops != nil {
		out.FallbackDrops = rr.FallbackDrops
	}
	if rr.Errors != nil {
		out.Errors = rr.Errors
	}
	return out
}

type s6OffReport struct {
	Case           string            `json:"case"`
	ResultJSON     string            `json:"result_json"`
	ScanJSON       string            `json:"scan_json"`
	ScanNormalized string            `json:"scan_normalized"`
	HTTP           map[string]int    `json:"http"`
	TraceOps       map[string]int    `json:"trace_ops"`
	GateEnv        map[string]string `json:"gate_env"`
}

func TestS6OffGolden(t *testing.T) {
	root := s6Root(t)
	tpl := s6LoadTemplate(t, root)
	segs := s6ASegs(t, root)

	cnt := &s6ReqCounter{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cnt.add(r.Method, r.URL.Path)
		http.FileServer(http.Dir(filepath.Join(root, "benchdata", "srcA"))).ServeHTTP(w, r)
	}))
	defer srv.Close()

	dir := t.TempDir()
	tracePath := filepath.Join(dir, "trace.jsonl")
	if err := TraceInit(tracePath); err != nil {
		t.Fatalf("TraceInit: %v", err)
	}
	defer TraceClose()

	cacheDir := filepath.Join(dir, "cache")
	p := &Parser{
		Client: srv.Client(), UA: "s6", Timeout: 60 * time.Second,
		Cache: &Cache{Dir: cacheDir, TTL: time.Hour},
	}
	// 块级缩略帧缓存会额外发 HEAD 探内容签名；本用例断言「闸门关闭时零 HEAD」，
	// 所以关掉缓存，保持与原口径一致。
	t.Setenv("QCB_RANGE_BLOCK_CACHE", "off")
	site := &Site{ID: "s6", CacheSubdir: "s6", AdTemplates: []AdTemplate{tpl}}
	p.Sites = []Site{*site}
	rr := p.detectRangeAds(segs, site, srv.URL+"/")
	p.saveRangeScanResult(site.CacheSubdir, "s6://link", "s6key", rr)
	TraceClose()

	scanBytes, err := os.ReadFile(filepath.Join(cacheDir, "s6", "scans", "s6key.json"))
	if err != nil {
		t.Fatalf("扫描记录读取失败: %v", err)
	}
	// scanned_at 是运行时间，比较前归一化；其余键/值必须完全一致（含是否多出 gate 字段）。
	var scanMap map[string]any
	if err := json.Unmarshal(scanBytes, &scanMap); err != nil {
		t.Fatalf("扫描记录解析失败: %v", err)
	}
	scanMap["scanned_at"] = "FIXED"
	scanNorm, _ := json.Marshal(scanMap)
	// httptest 端口每轮不同，URL 归一化后再比较。
	resBytes, _ := json.Marshal(s6Normalize(rr))
	resStr := strings.ReplaceAll(string(resBytes), srv.URL, "SRV")
	scanStr := strings.ReplaceAll(string(scanBytes), srv.URL, "SRV")
	scanNormStr := strings.ReplaceAll(string(scanNorm), srv.URL, "SRV")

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
	} else {
		t.Fatalf("trace 读取失败: %v", err)
	}

	env := map[string]string{
		"QCB_RANGE_GATE":   os.Getenv("QCB_RANGE_GATE"),
		"QCB_RANGE_GATE_K": os.Getenv("QCB_RANGE_GATE_K"),
	}
	rep := s6OffReport{
		Case: "A-3blocks", ResultJSON: resStr, ScanJSON: scanStr,
		ScanNormalized: scanNormStr,
		HTTP:           map[string]int{"head": cnt.head, "get": cnt.get},
		TraceOps:       traceOps, GateEnv: env,
	}
	out := os.Getenv("QCB_S6_OUT")
	if out == "" {
		out = filepath.Join(t.TempDir(), "s6_off.json")
	}
	b, _ := json.MarshalIndent(rep, "", " ")
	if err := os.WriteFile(out, b, 0644); err != nil {
		t.Fatalf("写输出失败: %v", err)
	}
	if cnt.head != 0 {
		t.Fatalf("闸门关闭时必须零 HEAD 请求，实际 %d", cnt.head)
	}
	for op := range traceOps {
		if strings.HasPrefix(op, "range.gate") {
			t.Fatalf("闸门关闭时不应出现 %s span", op)
		}
	}
	t.Logf("out=%s segs=%d gets=%d scan_bytes=%d", out, len(segs), cnt.get, len(scanBytes))
}
