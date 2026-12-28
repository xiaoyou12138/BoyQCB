package core

// S4 首播计时：走生产 MaterializeSegmentTrim（含抓取 / ffprobe / 编码 / 帧数校验），
// 把「帧数校验」这一项单独拆出来看。这个文件只用改前就存在的 API，
// 所以 S4 补丁反向应用后仍能跑出 before 数字。
//
//	go test ./internal/core -run TestS4FirstPlay -v -timeout 900s
//	QCB_S4_LABEL=before|after   产物目录 docs/range-clean/bench/s4/<label>/
//	QCB_S4_ROUNDS=3

import (
	"crypto/md5"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func s4EnvStr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// s4TraceOps 汇总一份 trace 里关心的几个 op 的总耗时与调用数。
func s4TraceOps(t *testing.T, path string) (map[string]float64, map[string]int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 trace: %v", err)
	}
	sum := map[string]float64{}
	cnt := map[string]int{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec struct {
			Op    string  `json:"op"`
			DurUS float64 `json:"dur_us"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		sum[rec.Op] += rec.DurUS / 1000
		cnt[rec.Op]++
	}
	return sum, cnt
}

// TestS4FirstPlay 首播冷路径计时：清空 trim 缓存 → 依次物化两段 → 记录 wall 与各阶段耗时。
func TestS4FirstPlay(t *testing.T) {
	label := s4EnvStr("QCB_S4_LABEL", "run")
	rounds := s1EnvInt("QCB_S4_ROUNDS", 3)
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	rp := bxStartReplay(t, srcDir, 0)
	cacheDir := bxDir(t, "s4cache_"+label)
	outDir := bxOut(t, "s4", label)
	p := bxParser(t, cacheDir, nil)

	// 两段典型首播裁剪：正片段 seg150 保留 100..400（300 帧）、短段 seg572 保留 0..100（100 帧）
	type trimCase struct {
		idx, start, end, total int
	}
	cases := []trimCase{{150, 100, 400, 445}, {572, 0, 100, 126}}
	fps := 25.0

	rows := []map[string]any{}
	for r := 1; r <= rounds; r++ {
		// 清缓存：只删本次实验的 trim 产物与 m3u8，保证每轮都是冷路径
		_ = os.RemoveAll(filepath.Join(cacheDir, "XG", "trims"))
		tracePath := filepath.Join(outDir, fmt.Sprintf("trace_%s_r%d.jsonl", label, r))
		_ = os.Remove(tracePath)
		if err := TraceInit(tracePath); err != nil {
			t.Fatalf("trace: %v", err)
		}
		TraceSetTrace(fmt.Sprintf("s4-%s-r%d", label, r))
		perTrim := []map[string]any{}
		total := 0.0
		for _, tc := range cases {
			si := bxSegIndexByID(c, tc.idx)
			if si < 0 {
				t.Fatalf("语料缺少段 %d", tc.idx)
			}
			trim := SegmentTrim{
				Index: tc.idx, SourceURL: rp.URL + "/" + c.Segs[si].File,
				StartFrame: tc.start, EndFrame: tc.end, TotalFrame: tc.total, FPS: fps,
				Duration: round6(float64(tc.end-tc.start)/fps + 1024.0/44100.0),
			}
			st := time.Now()
			path, err := p.MaterializeSegmentTrim(trim, "XG")
			ms := float64(time.Since(st).Microseconds()) / 1000
			if err != nil {
				t.Fatalf("轮%d 段%d: %v", r, tc.idx, err)
			}
			total += ms
			// 产物 md5：用来回答「换校验方法要不要 bump TrimEncoderVersion」
			var md5hex string
			if b, rerr := os.ReadFile(path); rerr == nil {
				sum := md5.Sum(b)
				md5hex = fmt.Sprintf("%x", sum)
			}
			perTrim = append(perTrim, map[string]any{
				"seg": tc.idx, "start": tc.start, "end": tc.end,
				"frames": tc.end - tc.start, "wall_ms": round3(ms),
				"out_bytes": fileSize(path), "md5": md5hex,
			})
			t.Logf("[%s] r%d 段%d %d..%d（%d 帧）物化 %.1fms md5=%s", label, r, tc.idx, tc.start, tc.end,
				tc.end-tc.start, ms, md5hex[:8])
		}
		TraceClose()
		sum, cnt := s4TraceOps(t, tracePath)
		row := map[string]any{
			"label": label, "round": r, "total_ms": round3(total), "trims": perTrim,
			"fetch_ms": sum["trim.fetch"], "probe_ms": sum["trim.probe"],
			"encode_ms": sum["trim.encode"], "count_ms": sum["trim.count_frames"],
			"count_calls": cnt["trim.count_frames"],
		}
		rows = append(rows, row)
		t.Logf("[%s] r%d 合计 %.1fms ｜ fetch=%.1f probe=%.1f encode=%.1f **count_frames=%.1f**（%d 次）",
			label, r, total, sum["trim.fetch"], sum["trim.probe"], sum["trim.encode"],
			sum["trim.count_frames"], cnt["trim.count_frames"])
	}
	totals := make([]float64, 0, len(rows))
	counts := make([]float64, 0, len(rows))
	for _, row := range rows {
		totals = append(totals, row["total_ms"].(float64))
		counts = append(counts, row["count_ms"].(float64))
	}
	sort.Float64s(totals)
	sc := append([]float64{}, counts...)
	sort.Float64s(sc)
	bxWriteJSON(t, filepath.Join(outDir, "firstplay.json"), map[string]any{
		"label": label, "rounds": rows,
		"total_median_ms": medianOf(totals), "total_min_ms": totals[0], "total_max_ms": totals[len(totals)-1],
		"count_median_ms": medianOf(sc), "count_min_ms": sc[0], "count_max_ms": sc[len(sc)-1],
	})
	t.Logf("[%s] 首播合计中位 %.1fms（极差 %.1f–%.1f） ｜ count_frames 中位 %.1fms（%.1f–%.1f）",
		label, medianOf(totals), totals[0], totals[len(totals)-1], medianOf(sc), sc[0], sc[len(sc)-1])
}

func medianOf(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	return v[len(v)/2]
}
