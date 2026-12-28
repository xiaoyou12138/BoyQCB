package core

// S2 端到端：走生产 detectRangeAds，把「S2 之前（逐段 ffprobe+ffmpeg）」与
// 「S2 之后（一次 pipe 拼接 + TS 位帧数/帧率）」的检测结果与耗时逐轮记下来。
//
//	go test ./internal/core -run TestS2Pipeline -v -timeout 900s
//	QCB_S2_LABEL=before|after  产物目录 docs/range-clean/bench/s2/<label>/
//	QCB_S2_ROUNDS=3
//
// 这个文件只依赖「改前也存在」的 API，所以 patch 反向应用后仍能编译运行。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func TestS2Pipeline(t *testing.T) {
	label := os.Getenv("QCB_S2_LABEL")
	if label == "" {
		label = "run"
	}
	rounds := s1EnvInt("QCB_S2_ROUNDS", 3)
	c := bxLoadCorpus(t, "A")
	outDir := bxOut(t, "s2", label)
	rp := bxStartReplay(t, bxDir(t, "srcA"), 0)

	segs := make([]Segment, len(c.Segs))
	for i, s := range c.Segs {
		segs[i] = Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc, DiscPair: s.DiscPair, Name: s.URL}
		if s.File != "" {
			segs[i].Name = rp.URL + "/" + s.File
		}
	}
	p := bxParser(t, filepath.Join(bxRoot(t), "benchdata", "s2cache_"+label), func(r *bxRules) {
		for i := range r.Sites {
			if r.Sites[i].ID == "xg" {
				r.Sites[i].AdTemplates = []AdTemplate{s2LoadTemplate(t)}
			}
		}
	})
	site := p.FindSite(bxFilmA)
	if site == nil || len(site.AdTemplates) == 0 {
		t.Fatal("模板未注入")
	}

	rows := []map[string]any{}
	for r := 1; r <= rounds; r++ {
		tracePath := filepath.Join(outDir, fmt.Sprintf("trace_%s_r%d.jsonl", label, r))
		_ = os.Remove(tracePath)
		if err := TraceInit(tracePath); err != nil {
			t.Fatalf("trace: %v", err)
		}
		TraceSetTrace(fmt.Sprintf("s2-%s-r%d", label, r))
		st := time.Now()
		rr := p.detectRangeAds(segs, site, rp.URL+"/")
		wall := float64(time.Since(st).Microseconds()) / 1000
		TraceClose()
		agg := bxAggregate(bxLoadTrace(t, tracePath))
		// 模板匹配的 span 名换过：S0 之前是 MatchAdTemplate，S0 起是 DetectMultiAnchor。
		// 两个都要累加，否则匹配成本会显示成 0（见 s0 report §12.2 的口径说明）。
		matchMs := agg["MatchAdTemplate"].SumMs + agg["DetectMultiAnchor"].SumMs
		matchN := agg["MatchAdTemplate"].N + agg["DetectMultiAnchor"].N
		sum := map[string]float64{
			"fetch_ms":   agg["readRangeBlock.fetch"].SumMs,
			"tsprobe_ms": agg["readRangeBlock.tsProbe"].SumMs,
			"decode_ms":  agg["readRangeBlock.decode"].SumMs,
			"match_ms":   matchMs,
		}
		row := map[string]any{
			"label": label, "round": r, "wall_ms": wall, "ops": sum,
			"decode_calls":  agg["readRangeBlock.decode"].N,
			"tsprobe_calls": agg["readRangeBlock.tsProbe"].N,
			"fetch_calls":   agg["readRangeBlock.fetch"].N,
			"match_calls":   matchN,
			"result":        s2ResultJSON(rr),
		}
		rows = append(rows, row)
		t.Logf("r%d wall=%.1fms fetch=%.1f tsprobe=%.1f decode=%.1f(decode调用 %d) match=%.1f",
			r, wall, sum["fetch_ms"], sum["tsprobe_ms"], sum["decode_ms"],
			agg["readRangeBlock.decode"].N, matchMs)
		if rr != nil {
			t.Logf("  结果: trims=%d drops=%v rangeHits=%d tpl=%v fallback=%v errs=%v",
				len(rr.Trims), rr.Drops, len(rr.RangeHits), rr.TemplateIDs, rr.FallbackDrops, rr.Errors)
		}
	}
	bxWriteJSON(t, filepath.Join(outDir, fmt.Sprintf("pipeline_%s.json", label)), rows)
}

func s2LoadTemplate(t *testing.T) AdTemplate {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(bxRoot(t), "docs", "range-clean", "bench", "ledger", "template_filmA.json"))
	if err != nil {
		t.Fatalf("读模板: %v", err)
	}
	var tpl AdTemplate
	if err := json.Unmarshal(b, &tpl); err != nil {
		t.Fatalf("解析模板: %v", err)
	}
	return tpl
}

// s2ResultJSON 把检测结果压成可逐字段比对的稳定结构。
func s2ResultJSON(rr *RangeDetectResult) any {
	if rr == nil {
		return nil
	}
	trims := make([]SegmentTrim, 0, len(rr.Trims))
	keys := make([]int, 0, len(rr.Trims))
	for k := range rr.Trims {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		trims = append(trims, rr.Trims[k])
	}
	drops := append([]int{}, rr.Drops...)
	fbs := append([]int{}, rr.FallbackDrops...)
	sort.Ints(drops)
	sort.Ints(fbs)
	hits := append([]SegmentRange{}, rr.RangeHits...)
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Index != hits[j].Index {
			return hits[i].Index < hits[j].Index
		}
		return hits[i].Start < hits[j].Start
	})
	return map[string]any{
		"trims": trims, "drops": drops, "fallback_drops": fbs, "range_hits": hits,
		"template_ids": rr.TemplateIDs, "block_segments": rr.BlockSegments, "errors": rr.Errors,
	}
}
