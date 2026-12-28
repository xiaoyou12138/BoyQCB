package core

// 耗时账本：在真实片源上跑「现网链路 + 已学模板」的完整流程，把每个阶段写成 JSON 行。
//
//	go test ./internal/core -run TestBenchLedgerA -v -timeout 1800s
//
// 产出：docs/range-clean/bench/ledger/{trace_A_cold.jsonl, ledger_A.json, ledger_A.csv}
// 口径：一次冷启动 = 清空 benchdata/cache → /api/clean（快返回 + 后台扫描）
//       → 再次 /api/clean（命中扫描记录）→ 逐段 MaterializeSegmentTrim（首播裁剪）

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

type bxTraceRec struct {
	T     int64          `json:"t"`
	Op    string         `json:"op"`
	DurUS int64          `json:"dur_us"`
	Tr    string         `json:"tr"`
	A     map[string]any `json:"a"`
}

func bxLoadTrace(t *testing.T, path string) []bxTraceRec {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open trace: %v", err)
	}
	defer f.Close()
	out := []bxTraceRec{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var r bxTraceRec
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			continue
		}
		out = append(out, r)
	}
	return out
}

func bxNum(a map[string]any, k string) float64 {
	if a == nil {
		return 0
	}
	switch v := a[k].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return 0
}

func bxStr(a map[string]any, k string) string {
	if a == nil {
		return ""
	}
	if v, ok := a[k].(string); ok {
		return v
	}
	return fmt.Sprint(a[k])
}

// bxAggregate 按 op 聚合。
func bxAggregate(recs []bxTraceRec) map[string]bxStats {
	groups := map[string][]time.Duration{}
	for _, r := range recs {
		groups[r.Op] = append(groups[r.Op], time.Duration(r.DurUS)*time.Microsecond)
	}
	out := map[string]bxStats{}
	for k, v := range groups {
		out[k] = bxStat(v)
	}
	return out
}

// bxLearnTemplate 用真实广告素材（整块 150-151）学模板，返回模板与学习耗时。
func bxLearnTemplate(t *testing.T, p *Parser, c *bxFilmCorpus, from, to int) (AdTemplate, time.Duration) {
	t.Helper()
	ranges := []LearnRange{}
	for i := from; i <= to; i++ {
		for _, s := range c.Segs {
			if s.Idx == i {
				ranges = append(ranges, LearnRange{Index: s.Idx, Dur: s.Dur, Start: 0, End: s.Dur,
					URL: s.URL, Kind: MarkAd})
			}
		}
	}
	if len(ranges) == 0 {
		t.Fatalf("找不到段 %d-%d 的 URL", from, to)
	}
	start := time.Now()
	tpls, fails := BuildTemplatesFromRanges(p.Client, p.UA, ranges, p.Timeout)
	d := time.Since(start)
	if len(tpls) == 0 {
		t.Fatalf("模板学习失败: %v", fails)
	}
	return tpls[0], d
}

func TestBenchLedgerA(t *testing.T) {
	if os.Getenv("QCB_BENCH_SKIP_NET") != "" {
		t.Skip("QCB_BENCH_SKIP_NET")
	}
	c := bxLoadCorpus(t, "A")
	cacheDir := filepath.Join(bxRoot(t), "benchdata", "cache")
	outDir := bxOut(t, "ledger")
	tracePath := filepath.Join(outDir, "trace_A_cold.jsonl")
	_ = os.Remove(tracePath)

	// ---- 1) 学模板（真实广告素材，等价于后台「段内时间区间」标记后点规则学习）
	p0 := bxParser(t, cacheDir, nil)
	tpl, learnDur := bxLearnTemplate(t, p0, c, 150, 151)
	t.Logf("模板学习：%d 样本，时长 %.3fs，帧率 %.3f，耗时 %v", len(tpl.Samples), tpl.Duration, tpl.FPS, learnDur)
	bxWriteJSON(t, filepath.Join(outDir, "template_filmA.json"), tpl)

	// 注入模板：模拟「站点已学模板」的现网状态
	var siteID string
	p := bxParser(t, cacheDir, func(r *bxRules) {
		for i := range r.Sites {
			if r.Sites[i].ID == "xg" {
				r.Sites[i].AdTemplates = []AdTemplate{tpl}
				siteID = r.Sites[i].ID
			}
		}
	})
	if siteID == "" {
		t.Fatalf("没有 xg 站点规则")
	}

	// ---- 2) 清空缓存（冷启动）
	_ = os.RemoveAll(cacheDir)
	_ = os.MkdirAll(cacheDir, 0755)

	// ---- 3) 冷请求：/api/clean
	if err := TraceInit(tracePath); err != nil {
		t.Fatalf("trace: %v", err)
	}
	TraceSetTrace("A-cold-request")
	t0 := time.Now()
	res1, det1 := p.Clean(bxFilmA, "http://local/clean")
	coldReq := time.Since(t0)
	t.Logf("冷请求: code=%d msg=%s 用时 %v", res1.Code, res1.Msg, coldReq)
	if det1 != nil {
		t.Logf("冷请求明细: 总段=%d 删=%d trims=%d", det1.TotalSegs, det1.AdsSegs, len(det1.Site.AdTemplates))
	}
	TraceSetTrace("A-bg-scan")

	// ---- 4) 等后台扫描完成（现网就是这样：第二次请求才能拿到精确版）
	scanDir := filepath.Join(cacheDir, "XG", "scans")
	deadline := time.Now().Add(5 * time.Minute)
	var scanMs int64
	startWait := time.Now()
	for time.Now().Before(deadline) {
		if ents, err := os.ReadDir(scanDir); err == nil && len(ents) > 0 {
			scanMs = time.Since(startWait).Milliseconds()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("后台扫描落盘用时 %dms（含排队）", scanMs)

	// ---- 5) 热请求：命中扫描记录，写出 plan + 裁剪列表
	TraceSetTrace("A-warm-request")
	t1 := time.Now()
	res2, det2 := p.Clean(bxFilmA, "http://local/clean")
	warmReq := time.Since(t1)
	t.Logf("热请求: code=%d msg=%s 用时 %v", res2.Code, res2.Msg, warmReq)
	_ = det2

	// 第三次请求：后台重建完成后，m3u8 缓存命中，应当毫秒级返回
	time.Sleep(1500 * time.Millisecond)
	TraceSetTrace("A-steadey-request")
	t2 := time.Now()
	res3, _ := p.Clean(bxFilmA, "http://local/clean")
	steadyReq := time.Since(t2)
	t.Logf("稳态请求(命中缓存): code=%d msg=%s 用时 %v", res3.Code, res3.Msg, steadyReq)

	// ---- 6) 首播裁剪：逐段 MaterializeSegmentTrim（缓存为空 = 冷）
	xgSite := p.FindSite(bxFilmA)
	if xgSite == nil {
		t.Fatalf("FindSite 未命中")
	}
	plan := ReadCleanPlan(cacheDir, xgSite.CacheSubdir, CacheKeyForSite(bxFilmA, xgSite))
	trims := []int{}
	if plan != nil {
		for idx := range plan.Trims {
			trims = append(trims, idx)
		}
	}
	sort.Ints(trims)
	TraceSetTrace("A-firstplay")
	trimDurs := []time.Duration{}
	for _, idx := range trims {
		tr := plan.Trims[idx]
		st := time.Now()
		path, err := p.MaterializeSegmentTrim(tr, "XG")
		d := time.Since(st)
		trimDurs = append(trimDurs, d)
		if err != nil {
			t.Logf("裁剪段 %d 失败: %v", idx, err)
			continue
		}
		stt, _ := os.Stat(path)
		t.Logf("裁剪段 %d: 帧 %d-%d/%d → %v 大小=%d", idx, tr.StartFrame, tr.EndFrame, tr.TotalFrame, d, stt.Size())
	}
	TraceClose()

	// ---- 7) 汇总
	recs := bxLoadTrace(t, tracePath)
	agg := bxAggregate(recs)

	// 逐段账本
	type segRow struct {
		Seg      int     `json:"seg"`
		Dur      float64 `json:"dur"`
		Bytes    int     `json:"bytes"`
		FetchMs  float64 `json:"fetch_ms"`
		DecodeMs float64 `json:"decode_ms"`
		Frames   int     `json:"frames"`
		ProbeMs  float64 `json:"probe_ms"`
		FFmpegMs float64 `json:"ffmpeg_ms"`
		MatchMs  float64 `json:"match_ms"`
	}
	rows := map[int]*segRow{}
	get := func(i int) *segRow {
		if rows[i] == nil {
			rows[i] = &segRow{Seg: i}
		}
		return rows[i]
	}
	for _, r := range recs {
		a := r.A
		seg := int(bxNum(a, "seg"))
		switch r.Op {
		case "readRangeBlock.fetch":
			x := get(seg)
			x.Bytes = int(bxNum(a, "bytes"))
			x.FetchMs = float64(r.DurUS) / 1000
		case "readRangeBlock.decode":
			x := get(seg)
			x.DecodeMs = float64(r.DurUS) / 1000
			x.Frames = int(bxNum(a, "frames"))
		case "decoder.ffprobe_fps":
			if x := rows[seg]; x != nil {
				x.ProbeMs = float64(r.DurUS) / 1000
			}
		case "decoder.ffmpeg_frames":
			if x := rows[seg]; x != nil {
				x.FFmpegMs = float64(r.DurUS) / 1000
			}
		case "trim.fetch":
			x := get(seg)
			x.FetchMs += float64(r.DurUS) / 1000
			x.Bytes = int(bxNum(a, "bytes"))
		case "trim.count_frames":
			x := get(seg)
			_ = x
		}
	}
	// 段时长
	for _, s := range c.Segs {
		if r, ok := rows[s.Idx]; ok {
			r.Dur = s.Dur
		}
	}
	list := make([]*segRow, 0, len(rows))
	for _, r := range rows {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Seg < list[j].Seg })

	csv := [][]string{{"seg", "dur_s", "bytes", "kbps", "fetch_ms", "probe_ms", "ffmpeg_ms", "decode_ms", "frames", "fps"}}
	for _, r := range list {
		kbps := 0.0
		if r.Dur > 0 {
			kbps = float64(r.Bytes*8) / r.Dur / 1000
		}
		fps := 0.0
		if r.Dur > 0 {
			fps = float64(r.Frames) / r.Dur
		}
		csv = append(csv, []string{fmt.Sprint(r.Seg), fmt.Sprintf("%.3f", r.Dur), fmt.Sprint(r.Bytes),
			fmt.Sprintf("%.0f", kbps), fmt.Sprintf("%.1f", r.FetchMs), fmt.Sprintf("%.1f", r.ProbeMs),
			fmt.Sprintf("%.1f", r.FFmpegMs), fmt.Sprintf("%.1f", r.DecodeMs), fmt.Sprint(r.Frames),
			fmt.Sprintf("%.2f", fps)})
	}
	bxWriteCSV(t, filepath.Join(outDir, "ledger_A.csv"), csv)

	// 阶段汇总（按 trace id 分组）
	byTrace := map[string]map[string][]time.Duration{}
	for _, r := range recs {
		tr := r.Tr
		if tr == "" {
			tr = "(none)"
		}
		if byTrace[tr] == nil {
			byTrace[tr] = map[string][]time.Duration{}
		}
		byTrace[tr][r.Op] = append(byTrace[tr][r.Op], time.Duration(r.DurUS)*time.Microsecond)
	}
	stage := map[string]map[string]bxStats{}
	for tr, m := range byTrace {
		stage[tr] = map[string]bxStats{}
		for op, d := range m {
			stage[tr][op] = bxStat(d)
		}
	}
	summary := map[string]any{
		"film":            "A/xg 52648",
		"total_segs":      c.TotalSegs,
		"total_dur_s":     round3(c.TotalDur),
		"cold_request_ms": float64(coldReq.Microseconds()) / 1000,
		"warm_request_ms": float64(warmReq.Microseconds()) / 1000,
		"steady_request_ms": float64(steadyReq.Microseconds()) / 1000,
		"bg_scan_wait_ms": scanMs,
		"trims":           len(trims),
		"trim_total_ms":   bxStat(trimDurs).SumMs,
		"trim_each_stats": bxStat(trimDurs),
		"ops":             agg,
		"stages":          stage,
		"segments":        list,
		"template":        map[string]any{"samples": len(tpl.Samples), "dur": tpl.Duration, "learn_ms": float64(learnDur.Microseconds()) / 1000},
	}
	bxWriteJSON(t, filepath.Join(outDir, "ledger_A.json"), summary)

	// 控制台摘要
	var ops []string
	for k := range agg {
		ops = append(ops, k)
	}
	sort.Strings(ops)
	for _, k := range ops {
		s := agg[k]
		t.Logf("%-26s n=%-3d sum=%8.1fms mean=%7.1f p95=%7.1f max=%7.1f", k, s.N, s.SumMs, s.MeanMs, s.P95Ms, s.MaxMs)
	}
	t.Logf("冷请求 %.1fms / 热请求 %.1fms / 后台扫描 %.0fms / 首播裁剪合计 %.1fms",
		coldReq.Seconds()*1000, warmReq.Seconds()*1000, float64(scanMs), bxStat(trimDurs).SumMs)
	_ = strings.TrimSpace
}
