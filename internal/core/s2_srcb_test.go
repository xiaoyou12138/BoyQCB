package core

// 片源 B 的单块实测（captain 指定：只跑一块 p50 18s + 一块 46s，不外推全片）。
//
//	go test ./internal/core -run TestS2SrcBBlock -v -timeout 900s
//
// 口径：抓取走本地重放（benchdata/srcB 574 个段文件），解码用线上同一函数 decodeThumbFramesPipe（pipeAll），
// 匹配用线上污染模板（tpl_725eed23b0ca14a9，713 帧 / 14 锚点 / 143 样本）+ 线上 BuildMultiAnchorSet/DetectMultiAnchor。
// 不下载任何东西、不改生产代码。

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestS2SrcBBlock(t *testing.T) {
	rounds := s1EnvInt("QCB_S2B_ROUNDS", 3)
	c := bxLoadCorpus(t, "B")
	outDir := bxOut(t, "s2")
	rp := bxStartReplay(t, bxDir(t, "srcB"), 0)

	segs := make([]Segment, len(c.Segs))
	for i, s := range c.Segs {
		segs[i] = Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc, DiscPair: s.DiscPair, Name: s.URL}
		if s.File != "" {
			segs[i].Name = rp.URL + "/" + s.File
		}
	}
	blocks := shortDiscBlocks(segs, rangeMaxBlockSec)
	if len(blocks) == 0 {
		t.Fatal("srcB 没有候选块")
	}
	blockDur := func(b rangeBlock) float64 {
		d := 0.0
		for i := b.Start; i <= b.End; i++ {
			d += segs[i].Dur
		}
		return d
	}
	pickNearest := func(want float64) int {
		best, bestDiff := 0, 1e9
		for i, b := range blocks {
			d := blockDur(b)
			diff := d - want
			if diff < 0 {
				diff = -diff
			}
			if diff < bestDiff {
				best, bestDiff = i, diff
			}
		}
		return best
	}

	p := bxParser(t, filepath.Join(bxRoot(t), "benchdata", "s2cache_srcb"), nil)
	site := p.FindSite(bxFilmB)
	if site == nil {
		t.Fatal("srcB 未命中站点")
	}
	tpl := s2LoadTemplate(t) // 线上污染模板：713 帧 / 14 锚点 / 143 样本
	site.AdTemplates = []AdTemplate{tpl}
	set, err := BuildMultiAnchorSet(&site.AdTemplates[0], rangeMultiAnchorParams)
	if err != nil {
		t.Fatalf("BuildMultiAnchorSet: %v", err)
	}
	t.Logf("模板 %s：%d 帧 / 锚点 %d / 密帧 %d；srcB 候选块 %d 个，全部段数 %d",
		tpl.ID, tpl.FrameCount, len(set.Anchors), len(set.Dense), len(blocks), len(segs))

	rows := []map[string]any{}
	targets := []struct {
		name string
		want float64
	}{{"p50_18s", 18.0}, {"max_46s", 46.0}}
	for _, tg := range targets {
		bi := pickNearest(tg.want)
		blk := blocks[bi]
		nsegs := blk.End - blk.Start + 1
		dur := blockDur(blk)
		// 首轮先把段字节抓下来并做 TS 位帧数（后续轮只重复「抓取」这一步以取中位数）
		for r := 1; r <= rounds; r++ {
			// ---- 抓取
			fetchStart := time.Now()
			raws := make([][]byte, 0, nsegs)
			for i := blk.Start; i <= blk.End; i++ {
				raw, ferr := fetchTSResource(p.Client, segmentURL(rp.URL+"/", segs[i].Name), p.UA, 160<<20)
				if ferr != nil {
					t.Fatalf("抓取段 %d: %v", segs[i].Idx, ferr)
				}
				raws = append(raws, raw)
			}
			fetchMs := float64(time.Since(fetchStart).Microseconds()) / 1000
			totalBytes := 0
			for _, raw := range raws {
				totalBytes += len(raw)
			}
			// ---- TS 位帧数（与解码交叉校验）
			sumTS := 0
			for _, raw := range raws {
				sumTS += probeTSStream(raw).Frames
			}
			// ---- pipeAll 解码
			dctx, dcancel := context.WithTimeout(context.Background(), decodeTimeout(len(raws)))
			decStart := time.Now()
			frames, derr := decodeThumbFramesPipe(dctx, raws)
			dcancel()
			decMs := float64(time.Since(decStart).Microseconds()) / 1000
			if derr != nil {
				t.Fatalf("解码: %v", derr)
			}
			nframes := len(frames) / (templateThumbW * templateThumbH)
			// ---- 匹配（线上污染模板；Build 与 Detect 分开计）
			bsStart := time.Now()
			bset, berr := BuildMultiAnchorSet(&site.AdTemplates[0], rangeMultiAnchorParams)
			bsMs := float64(time.Since(bsStart).Microseconds()) / 1000
			if berr != nil {
				t.Fatalf("BuildMultiAnchorSet: %v", berr)
			}
			mtStart := time.Now()
			h := DetectMultiAnchor(bset, frames, nframes, 25.0)
			mtMs := float64(time.Since(mtStart).Microseconds()) / 1000
			row := map[string]any{
				"block": tg.name, "from": segs[blk.Start].Idx, "to": segs[blk.End].Idx,
				"segs": nsegs, "dur_s": dur, "bytes": totalBytes, "round": r,
				"frames_decoded": nframes, "frames_ts": sumTS, "boundary_exact": nframes == sumTS,
				"fetch_ms": fetchMs, "decode_ms": decMs, "build_ms": bsMs, "match_ms": mtMs,
				"hit": h.Hit, "start": h.StartFrame, "end": h.EndFrame, "score": h.Score,
			}
			rows = append(rows, row)
			t.Logf("%-9s 段 %d–%d (%d 段 / %.1fs / %.1fMB) r%d：抓取 %7.1fms  解码 %7.1fms  匹配 %6.1fms（Build %5.1fms）帧 %d/%d %s",
				tg.name, segs[blk.Start].Idx, segs[blk.End].Idx, nsegs, dur,
				float64(totalBytes)/(1<<20), r, fetchMs, decMs, mtMs, bsMs, nframes, sumTS,
				map[bool]string{true: "边界精确", false: "帧数不等!"}[nframes == sumTS])
		}
	}
	// 把 B 的全部候选块时长也写出来，便于用「两点实测」外推
	blockDurs := make([]float64, 0, len(blocks))
	for _, b := range blocks {
		blockDurs = append(blockDurs, blockDur(b))
	}
	bxWriteJSON(t, filepath.Join(outDir, "srcB_block.json"), map[string]any{
		"template": map[string]any{"id": tpl.ID, "frames": tpl.FrameCount, "anchors": len(set.Anchors), "dense": len(set.Dense)},
		"blocks_total": len(blocks), "segs_total": len(segs),
		"total_dur_s": func() float64 { s := 0.0; for _, d := range blockDurs { s += d }; return s }(),
		"block_durs": blockDurs, "rows": rows,
	})
}
