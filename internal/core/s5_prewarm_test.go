package core

// S5 证据实验（只在 S5 代码在位时编译）：
//   1. 线程策略：同一区间在 ffmpeg 默认 / -threads 1/2/4/8 五档下的产物 md5 —— 证明
//      「一旦显式指定 -threads 就必须 bump TrimEncoderVersion」，也给出「保持默认」的依据；
//   2. 并发确定性：3 个不同区间顺序物化 vs 并发物化，md5 是否相同 —— 证明后台预热
//      与前台播放即便同时跑，也不会产出不同字节；
//   3. 预热选择：扫描写回记录后，后台是否**只**物化了段序最小的那个 trim，以及耗时。
//
//	go test ./internal/core -run 'TestS5' -v -timeout 1800s
//	产物：docs/range-clean/bench/s5/<QCB_S5_LABEL>/

import (
	"bytes"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// s5EncodeThreads 复刻生产 MaterializeSegmentTrim 的编码参数，额外附加 -threads（可空）。
// 与 s4 的编码器保持独立，避免两个补丁互相依赖。
func s5EncodeThreads(t *testing.T, in, out string, startFrame, endFrame int, threads string) time.Duration {
	t.Helper()
	vf := fmt.Sprintf("trim=start_frame=%d:end_frame=%d,setpts=PTS-STARTPTS", startFrame, endFrame)
	args := []string{"-hide_banner", "-y", "-v", "error", "-i", in, "-map", "0:v:0", "-an", "-vf", vf}
	args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "18", "-pix_fmt", "yuv420p")
	if threads != "" {
		args = append(args, "-threads", threads)
	}
	args = append(args, "-muxdelay", "0", "-muxpreload", "0", "-f", "mpegts", out)
	st := time.Now()
	cmd := exec.Command(bxFFmpegPath(t), args...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("encode threads=%s: %v %s", threads, err, errBuf.String())
	}
	return time.Since(st)
}

func s5MD5(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	sum := md5.Sum(b)
	return fmt.Sprintf("%x", sum)
}

// TestS5ThreadVariants 五档线程数的产物 md5。
func TestS5ThreadVariants(t *testing.T) {
	label := s5EnvStr("QCB_S5_LABEL", "run")
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	work := bxDir(t, "s5threads")
	si := bxSegIndexByID(c, 572) // 126 帧的短段，编码快
	if si < 0 {
		t.Fatal("语料缺少段 572")
	}
	src := filepath.Join(srcDir, c.Segs[si].File)

	rows := []map[string]any{}
	base := ""
	for _, variant := range []struct{ name, threads string }{
		{"default", ""}, {"t1", "1"}, {"t2", "2"}, {"t4", "4"}, {"t8", "8"},
	} {
		out := filepath.Join(work, "thr_"+variant.name+".ts")
		_ = os.Remove(out)
		d := s5EncodeThreads(t, src, out, 0, 100, variant.threads)
		md := s5MD5(t, out)
		if base == "" {
			base = md
		}
		rows = append(rows, map[string]any{
			"variant": variant.name, "threads": variant.threads, "md5": md,
			"ms": round3(float64(d.Microseconds()) / 1000), "bytes": fileSize(out),
			"same_as_default": md == base,
		})
		t.Logf("%-8s threads=%-3q md5=%s %.0fms %dB 与默认相同=%v",
			variant.name, variant.threads, md[:12], float64(d.Microseconds())/1000, fileSize(out), md == base)
	}
	bxWriteJSON(t, filepath.Join(bxOut(t, "s5", label), "thread_variants.json"), map[string]any{
		"label": label, "seg": 572, "start": 0, "end": 100, "rows": rows,
	})
}

// TestS5ConcurrentDeterminism 顺序 vs 并发物化：字节是否一致。
func TestS5ConcurrentDeterminism(t *testing.T) {
	label := s5EnvStr("QCB_S5_LABEL", "run")
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	rp := bxStartReplay(t, srcDir, 0)
	cacheDir := bxDir(t, "s5cache_conc")
	p := bxParser(t, cacheDir, nil)

	type tc struct {
		idx, start, end, total int
	}
	cases := []tc{{150, 100, 400, 445}, {572, 0, 100, 126}, {575, 0, 100, 150}}
	mk := func(cs tc) SegmentTrim {
		si := bxSegIndexByID(c, cs.idx)
		if si < 0 {
			t.Fatalf("语料缺少段 %d", cs.idx)
		}
		return SegmentTrim{Index: cs.idx, SourceURL: rp.URL + "/" + c.Segs[si].File,
			StartFrame: cs.start, EndFrame: cs.end, TotalFrame: cs.total, FPS: 25,
			Duration: round6(float64(cs.end-cs.start)/25.0 + 1024.0/44100.0)}
	}
	clearTrims := func() { _ = os.RemoveAll(filepath.Join(cacheDir, "XG", "trims")) }

	seq := map[int]string{}
	for _, cs := range cases {
		clearTrims()
		path, err := p.MaterializeSegmentTrim(mk(cs), "XG")
		if err != nil {
			t.Fatalf("顺序物化段%d: %v", cs.idx, err)
		}
		seq[cs.idx] = s5MD5(t, path)
	}
	clearTrims()
	conc := map[int]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := time.Now()
	for _, cs := range cases {
		wg.Add(1)
		go func(cs tc) {
			defer wg.Done()
			path, err := p.MaterializeSegmentTrim(mk(cs), "XG")
			if err != nil {
				t.Errorf("并发物化段%d: %v", cs.idx, err)
				return
			}
			md := s5MD5(t, path)
			mu.Lock()
			conc[cs.idx] = md
			mu.Unlock()
		}(cs)
	}
	wg.Wait()
	concMs := float64(time.Since(start).Microseconds()) / 1000

	rows := []map[string]any{}
	allSame := true
	for _, cs := range cases {
		same := seq[cs.idx] == conc[cs.idx]
		if !same {
			allSame = false
		}
		rows = append(rows, map[string]any{
			"seg": cs.idx, "seq_md5": seq[cs.idx], "concurrent_md5": conc[cs.idx], "same": same,
		})
		t.Logf("段%d 顺序=%s 并发=%s 相同=%v", cs.idx, seq[cs.idx][:12], conc[cs.idx][:12], same)
	}
	bxWriteJSON(t, filepath.Join(bxOut(t, "s5", label), "concurrency_determinism.json"), map[string]any{
		"label": label, "rows": rows, "all_same": allSame, "concurrent_ms": round3(concMs),
	})
	if !allSame {
		t.Fatal("并发物化与顺序物化字节不同 → 后台预热会污染缓存")
	}
}

// TestS5PrewarmSelects 扫描写回记录后，后台只预热「段序最小」的 trim。
func TestS5PrewarmSelects(t *testing.T) {
	label := s5EnvStr("QCB_S5_LABEL", "run")
	c := bxLoadCorpus(t, "A")
	rp := bxStartReplay(t, bxDir(t, "srcA"), 0)
	cacheDir := bxDir(t, "s5cache_prewarm")
	outDir := bxOut(t, "s5", label)
	// 自备模板与 segs（不依赖其它步骤的测试文件，补丁可独立回滚）
	var tpl AdTemplate
	tplB, err := os.ReadFile(filepath.Join(bxRoot(t), "docs", "range-clean", "bench", "ledger", "template_filmA.json"))
	if err != nil {
		t.Fatalf("读模板: %v", err)
	}
	if err := json.Unmarshal(tplB, &tpl); err != nil {
		t.Fatalf("解析模板: %v", err)
	}
	p := bxParser(t, cacheDir, func(r *bxRules) {
		for i := range r.Sites {
			if r.Sites[i].ID == "xg" {
				r.Sites[i].AdTemplates = []AdTemplate{tpl}
			}
		}
	})
	segs := make([]Segment, len(c.Segs))
	for i, s := range c.Segs {
		segs[i] = Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc, DiscPair: s.DiscPair, Name: s.URL}
		if s.File != "" {
			segs[i].Name = rp.URL + "/" + s.File
		}
	}
	site := p.FindSite(bxFilmA)
	if site == nil || len(site.AdTemplates) == 0 {
		t.Fatal("模板未注入")
	}
	// 干净起点
	_ = os.RemoveAll(filepath.Join(cacheDir, "XG", "trims"))
	_ = os.RemoveAll(filepath.Join(cacheDir, "XG", "scans"))

	tracePath := filepath.Join(outDir, fmt.Sprintf("trace_%s.jsonl", label))
	_ = os.Remove(tracePath)
	if err := TraceInit(tracePath); err != nil {
		t.Fatalf("trace: %v", err)
	}
	TraceSetTrace("s5-" + label)
	job := &rangeScanJob{p: p, link: bxFilmA, cacheBase: "", site: *site, key: "s5key", base: rp.URL + "/",
		segs: segs}
	st := time.Now()
	job.run() // 检测 + 写回记录 + 排预热（cacheBase 为空 → 不重建净化列表，避免真网络）
	jobMs := float64(time.Since(st).Microseconds()) / 1000

	// 从扫描记录里读出 trims（生产产物，不靠测试自己算）
	var rec rangeScanRecord
	recPath := p.Cache.rangeScanPath(site.CacheSubdir, "s5key")
	b, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatalf("读扫描记录: %v", err)
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("解析扫描记录: %v", err)
	}
	if len(rec.Trims) == 0 {
		t.Fatalf("扫描没有产出 trims（跳过预热验证），记录=%s", string(b))
	}
	want, ok := firstTrim(rec.Trims)
	if !ok {
		t.Fatal("firstTrim 没有选出段")
	}

	// 等首个 trim 产物出现（预热是后台的：job.run 必须已经返回）
	wantPath := TrimCachePath(p.Cache.Dir, site.CacheSubdir, want)
	deadline := time.Now().Add(60 * time.Second)
	var prewarmMs float64 = -1
	for time.Now().Before(deadline) {
		if stt, err := os.Stat(wantPath); err == nil && stt.Size() > 0 {
			prewarmMs = float64(time.Since(st).Microseconds()) / 1000
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	TraceClose()
	sum, cnt := s4TraceOps(t, tracePath)

	// 其余 trim 不应该被预热
	others := []int{}
	for idx := range rec.Trims {
		if idx == want.Index {
			continue
		}
		others = append(others, idx)
	}
	sort.Ints(others)
	leaked := []int{}
	for _, idx := range others {
		tr := rec.Trims[idx]
		if stt, err := os.Stat(TrimCachePath(p.Cache.Dir, site.CacheSubdir, tr)); err == nil && stt.Size() > 0 {
			leaked = append(leaked, idx)
		}
	}

	row := map[string]any{
		"label": label, "job_ms": round3(jobMs),
		"trim_indexes": others2all(rec.Trims), "first_trim": want.Index,
		"first_from": want.StartFrame, "first_to": want.EndFrame,
		"prewarm_wall_ms": round3(prewarmMs), "prewarm_span_ms": round3(sum["trim.prewarm"]),
		"prewarm_spans": cnt["trim.prewarm"], "materialize_spans": cnt["trim.materialize"],
		"encode_ms": sum["trim.encode"], "count_ms": sum["trim.count_frames"],
		"fetch_ms": sum["trim.fetch"], "probe_ms": sum["trim.probe"],
		"materialize_ms": sum["trim.materialize"],
		"detect_ms": sum["range.detect"],
		"others_materialized": leaked, "out_bytes": fileSize(wantPath),
		"trims": func() map[string]any {
			m := map[string]any{}
			for idx, tr := range rec.Trims {
				m[fmt.Sprint(idx)] = map[string]any{"from": tr.StartFrame, "to": tr.EndFrame,
					"frames": tr.EndFrame - tr.StartFrame, "url": tr.SourceURL}
			}
			return m
		}(),
	}
	bxWriteJSON(t, filepath.Join(outDir, "prewarm.json"), row)
	t.Logf("job=%.0fms（其中 range.detect=%.0fms，作业自身开销 %.0fms）首个 trim=段%d(%d..%d，%d 帧) 预热完成 @ %.0fms（span %.0fms） 其余已物化=%v 产物=%dB",
		jobMs, sum["range.detect"], jobMs-sum["range.detect"], want.Index, want.StartFrame, want.EndFrame,
		want.EndFrame-want.StartFrame, prewarmMs, sum["trim.prewarm"], leaked, fileSize(wantPath))
	for _, idx := range others2all(rec.Trims) {
		tr := rec.Trims[idx]
		t.Logf("  trim 段%d %d..%d（%d 帧）", idx, tr.StartFrame, tr.EndFrame, tr.EndFrame-tr.StartFrame)
	}
	if prewarmMs < 0 {
		t.Fatal("60s 内没等到首个 trim 的产物")
	}
	if len(leaked) > 0 {
		t.Fatalf("除首个 trim 外还被物化了：%v（应当只做 1 段）", leaked)
	}
	// 作业自身开销（除检测外）必须很小：预热在后台，不能算进扫描作业的墙钟
	if overhead := jobMs - sum["range.detect"]; overhead > 300 {
		t.Fatalf("job.run 被预热挡住了：作业自身开销 %.0fms（应 < 300ms）", overhead)
	}
}

// others2all 把 trims 的段号排序后返回，便于报告核对。
func others2all(trims map[int]SegmentTrim) []int {
	all := make([]int, 0, len(trims))
	for idx := range trims {
		all = append(all, idx)
	}
	sort.Ints(all)
	return all
}

var _ = strings.TrimSpace
