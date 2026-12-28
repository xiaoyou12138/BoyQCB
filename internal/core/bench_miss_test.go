package core

// 漏判复查：账本在真实片源上暴露「第二个广告位没被模板命中」。
// 这里只做度量，不改线上代码：验证两种廉价修法能否找回该块。
//
//	go test ./internal/core -run TestBenchExpMiss -v -timeout 900s

import (
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestBenchExpMiss(t *testing.T) {
	tplPath := filepath.Join(bxOut(t, "ledger"), "template_filmA.json")
	var tpl AdTemplate
	if err := jsonUnmarshalFile(tplPath, &tpl); err != nil {
		t.Fatalf("模板: %v", err)
	}
	fps := tpl.FPS
	blockPath := filepath.Join(bxOut(t, "exp3"), "block1_450-452.ts")
	frames, n, _ := bxDecodeCustom(t, blockPath, nil, nil)
	if n == 0 {
		t.Skip("缺少 block1 帧")
	}
	outDir := bxOut(t, "exp_miss")
	rows := []map[string]any{}

	// A) 现状：整段模板（28.52s = 713 帧）→ adLen > frameCount 直接放弃
	st, sc, ok := MatchAdTemplate(&tpl, frames, n, fps)
	adLen := int(math.Round(tpl.Duration * fps))
	t.Logf("A 现状：块 %d 帧 < 模板 %d 帧 → 命中=%v 起始=%d 分数=%.2f", n, adLen, ok, st, sc)
	rows = append(rows, map[string]any{"method": "整段模板(现状)", "hit": ok, "start": st, "score": r3(sc)})

	// B) 把模板截到块长：仍是同一份素材，只是允许块短 2s
	trunc := tpl
	trunc.FrameCount = n
	trunc.Duration = float64(n) / fps
	kept := trunc.Samples[:0]
	for _, s := range tpl.Samples {
		if int(math.Round(s.Time*fps)) < n {
			kept = append(kept, s)
		}
	}
	trunc.Samples = kept
	st2, sc2, ok2 := MatchAdTemplate(&trunc, frames, n, fps)
	t.Logf("B 模板截到块长（%.2fs）：命中=%v 起始=%d 分数=%.2f", trunc.Duration, ok2, st2, sc2)
	rows = append(rows, map[string]any{"method": "模板截到块长", "hit": ok2, "start": st2, "score": r3(sc2)})

	// C) 多锚点短模板：每 2s 取一个 6s 子模板，任一对上即命中
	bestOff, bestScore, bestHit, bestStart := -1, math.MaxFloat64, false, -1
	matchStart := time.Now()
	for off := 0; off+150 <= int(math.Round(tpl.Duration*fps)); off += 50 {
		sub := AdTemplate{ID: fmt.Sprintf("sub%d", off), Version: 1, Width: tpl.Width, Height: tpl.Height,
			FPS: fps, FrameCount: 150, Duration: 6.0, SampleEvery: tpl.SampleEvery}
		for _, s := range tpl.Samples {
			fi := int(math.Round(s.Time * fps))
			if fi >= off && fi < off+150 {
				sub.Samples = append(sub.Samples, TemplateSample{Time: float64(fi-off) / fps, Thumb: s.Thumb})
			}
		}
		s0, sc0, ok0 := MatchAdTemplate(&sub, frames, n, fps)
		if sc0 < bestScore {
			bestScore, bestOff, bestHit, bestStart = sc0, off, ok0, s0
		}
	}
	multiMs := ms(time.Since(matchStart))
	t.Logf("C 多锚点 6s 子模板：最佳锚点=%d 帧 命中=%v 起始=%d 分数=%.2f（匹配耗时 %.0fms）",
		bestOff, bestHit, bestStart, bestScore, multiMs)
	rows = append(rows, map[string]any{"method": "多锚点6s子模板", "anchor": bestOff, "hit": bestHit,
		"start": bestStart, "score": r3(bestScore), "match_ms": multiMs})

	// D) 对照：同一套子模板在正片块（572-582）上的最高分，确认不是「谁来都命中」
	bodyPath := filepath.Join(bxOut(t, "exp3"), "block2_572-582.ts")
	bf, bn, _ := bxDecodeCustom(t, bodyPath, nil, nil)
	_, bodyScore := 0.0, math.MaxFloat64
	if bn > 0 {
		for off := 0; off+150 <= int(math.Round(tpl.Duration*fps)); off += 50 {
			sub := AdTemplate{ID: "sub", Version: 1, Width: tpl.Width, Height: tpl.Height, FPS: fps,
				FrameCount: 150, Duration: 6.0, SampleEvery: tpl.SampleEvery}
			for _, s := range tpl.Samples {
				fi := int(math.Round(s.Time * fps))
				if fi >= off && fi < off+150 {
					sub.Samples = append(sub.Samples, TemplateSample{Time: float64(fi-off) / fps, Thumb: s.Thumb})
				}
			}
			_, sc0, _ := MatchAdTemplate(&sub, bf, bn, fps)
			if sc0 < bodyScore {
				bodyScore = sc0
			}
		}
		t.Logf("D 正片块对照：子模板最高分 %.2f（阈值 %.1f）", bodyScore, templateMaxDiff)
	}
	bxWriteJSON(t, filepath.Join(outDir, "miss_recheck.json"), map[string]any{"rows": rows,
		"body_block_best_score": r3(bodyScore), "threshold": templateMaxDiff, "block_frames": n,
		"template_frames": adLen})
}

// r3 是 round3 的安全版：MaxFloat64 乘 1000 会溢出成 +Inf，JSON 无法编码。
func r3(v float64) float64 {
	if math.IsInf(v, 0) || math.IsNaN(v) || math.Abs(v) > 1e12 {
		return -1
	}
	return round3(v)
}
