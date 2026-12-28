package core

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 合成用例：模板 3 帧（16x16 灰度块值 10/40/70），候选块 = 2 帧正片 + 3 帧广告 + 2 帧正片。
func syntheticFrames(fill []byte, n int) ([]byte, int) { return fill, n }

func syntheticThumb(v byte) []byte {
	n := templateThumbW * templateThumbH
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(int(v) + i%7)
	}
	return b
}

func syntheticTemplate(vals ...byte) *AdTemplate {
	n := templateThumbW * templateThumbH
	tpl := &AdTemplate{ID: "syn", Version: 1, Width: templateThumbW, Height: templateThumbH,
		FPS: 25, FrameCount: len(vals), Duration: float64(len(vals)) / 25}
	for i, v := range vals {
		t := syntheticThumb(v)
		tpl.Dense = append(tpl.Dense, TemplateSample{Time: float64(i) / 25, Thumb: t})
		if i%5 == 0 {
			tpl.Samples = append(tpl.Samples, TemplateSample{Time: float64(i) / 25, Thumb: t})
		}
	}
	_ = n
	return tpl
}

func syntheticBlock(bodyVal, adVal byte, bodyBefore, adFrames, bodyAfter int) []byte {
	n := templateThumbW * templateThumbH
	out := make([]byte, 0, (bodyBefore+adFrames+bodyAfter)*n)
	appendN := func(v byte, cnt int) {
		t := syntheticThumb(v)
		for i := 0; i < cnt; i++ {
			out = append(out, t...)
		}
	}
	appendN(bodyVal, bodyBefore)
	appendN(adVal, adFrames)
	appendN(bodyVal, bodyAfter)
	return out
}

func TestLibraryExtendSynthetic(t *testing.T) {
	// 模板：5 帧素材（每帧内容不同，像一支会动的广告）。
	// 候选块：正片 10 帧 + 模板前 3 帧（作为"命中"）+ 后 2 帧（同素材的剩余）+ 正片 10 帧。
	n := templateThumbW * templateThumbH
	_ = n
	tplA := syntheticThumb(90)
	// 素材帧 = 90 + 每帧偏移，使 5 帧各不相同
	mkFrames := func(off int, cnt int) []byte {
		out := make([]byte, 0, cnt*n)
		for k := 0; k < cnt; k++ {
			t := syntheticThumb(byte(off + k*3))
			out = append(out, t...)
		}
		return out
	}
	body := make([]byte, 0)
	for k := 0; k < 20; k++ {
		bt := syntheticThumb(200)
		for i := range bt {
			bt[i] = byte(i % 251)
		}
		body = append(body, bt...)
	}
	ad := mkFrames(90, 5)
	frames := append(append(append([]byte{}, body...), ad...), body...)
	_ = tplA
	tpl := &AdTemplate{ID: "syn", Version: 1, Width: templateThumbW, Height: templateThumbH, FPS: 25,
		FrameCount: 5, Duration: 0.2}
	for k := 0; k < 5; k++ {
		t := syntheticThumb(byte(90 + k*3))
		tpl.Dense = append(tpl.Dense, TemplateSample{Time: float64(k) / 25, Thumb: t})
		tpl.Samples = append(tpl.Samples, TemplateSample{Time: float64(k) / 25, Thumb: t})
	}
	frameCount := len(frames) / (templateThumbW * templateThumbH)
	// 命中只覆盖模板前 3 帧（例如模板被截短）：块内 20..23。
	st, en, ok := libraryExtendFromHit(tpl, frames, frameCount, 25, 20, 23, 0)
	if !ok || st != 20 || en != 25 {
		t.Fatalf("应把命中 [20,23) 扩展到素材真实范围 [20,25)，实际 [%d,%d) ok=%v", st, en, ok)
	}
	// 正片区域不应被误延伸：给一个"命中"落在正片里（模拟误判），确认区间仍在正片内不会扩散到广告。
	st2, en2, _ := libraryExtendFromHit(tpl, frames, frameCount, 25, 0, 2, 0)
	if st2 != 0 || en2 != 2 {
		t.Fatalf("正片区命中不应延伸：实际 [%d,%d)", st2, en2)
	}
	// 命中区间与素材帧完全不符时应拒绝延伸。
	st3, en3, ok3 := libraryExtendFromHit(tpl, frames, frameCount, 25, 5, 8, 0)
	if ok3 || st3 != 5 || en3 != 8 {
		t.Fatalf("非素材帧不应延伸：实际 [%d,%d) ok=%v", st3, en3, ok3)
	}
}

// 真实数据回归（设置 QCB_XG_BLOCKS 指向含 A_151.ts / A_452.ts / B_152.ts 等文件的目录时运行）。
// 模板 = 52233 段 151 的前 11s（275 帧），这是 range.13 验收时用户实际学到的那支。
// 期望：同一支素材在别的块/别的片里可能更长——11s 模板对应 12.4s 的素材，延伸后应覆盖完整素材。
func TestLibraryExtendRealBlocks(t *testing.T) {
	dir := os.Getenv("QCB_XG_BLOCKS")
	if dir == "" {
		t.Skip("set QCB_XG_BLOCKS to run real-block regression")
	}
	load := func(name string) ([]byte, int, float64) {
		path := filepath.Join(dir, name)
		frames, count, fps, err := extractVideoFramesFile(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return frames, count, fps
	}
	a151, n151, _ := load("A_151.ts")
	n := templateThumbW * templateThumbH
	tpl := &AdTemplate{ID: "tpl_11s", Version: 1, Width: templateThumbW, Height: templateThumbH,
		FPS: 25, FrameCount: 275, Duration: 11}
	for i := 0; i < 275 && i < n151; i++ {
		thumb := append([]byte(nil), a151[i*n:(i+1)*n]...)
		tpl.Dense = append(tpl.Dense, TemplateSample{Time: float64(i) / 25, Thumb: thumb})
		if i%5 == 0 {
			tpl.Samples = append(tpl.Samples, TemplateSample{Time: float64(i) / 25, Thumb: thumb})
		}
	}
	cases := []struct {
		file               string
		wantStart, wantEnd int // 期望延伸后的区间（块内帧）
	}{
		{"A_151.ts", 0, 310},
		{"A_452.ts", 0, 173},
		{"B_152.ts", 0, 199},
		{"B_151.ts", 0, 115},
	}
	for _, c := range cases {
		frames, count, _ := load(c.file)
		// 先用真实检测拿到命中区间（多锚点），再做素材库延伸。
		set, err := BuildMultiAnchorSet(tpl, DefaultMultiAnchorParams())
		if err != nil {
			t.Fatal(err)
		}
		st := time.Now()
		h := DetectMultiAnchor(set, frames, count, 25)
		if !h.Hit {
			t.Fatalf("%s 应命中 11s 模板", c.file)
		}
		es, ee, ok := libraryExtendFromHit(tpl, frames, count, 25, h.StartFrame, h.EndFrame, 0)
		if !ok || es != c.wantStart || ee != c.wantEnd {
			t.Fatalf("%s 命中 [%d,%d) 延伸后应为 [%d,%d)，实际 [%d,%d) ok=%v（耗时 %v）",
				c.file, h.StartFrame, h.EndFrame, c.wantStart, c.wantEnd, es, ee, ok, time.Since(st))
		}
		t.Logf("%s hit=[%d,%d) -> extended [%d,%d) (%v)", c.file, h.StartFrame, h.EndFrame, es, ee, time.Since(st))
	}
	// 跨段广告：A 片 450/451/452 三段拼成一个块（305+118+260=683 帧），赌场素材从 450 的 11.16s
	// 一直延伸到 452 的 6.92s（6.92s 之后是正片）：305+118+172=595，所以终点是 596（不含）。
	{
		var frames []byte
		for _, f := range []string{"A_450.ts", "A_451.ts", "A_452.ts"} {
			fr, _, _ := load(f)
			frames = append(frames, fr...)
		}
		count := len(frames) / (templateThumbW * templateThumbH)
		set, _ := BuildMultiAnchorSet(tpl, DefaultMultiAnchorParams())
		h := DetectMultiAnchor(set, frames, count, 25)
		if !h.Hit {
			t.Fatalf("A_450-452 整块应命中 11s 模板")
		}
		es, ee, ok := libraryExtendFromHit(tpl, frames, count, 25, h.StartFrame, h.EndFrame, 0)
		if !ok || es != 279 || ee != 596 {
			t.Fatalf("A_450-452 命中 [%d,%d) 延伸后应为 [279,596)，实际 [%d,%d) ok=%v",
				h.StartFrame, h.EndFrame, es, ee, ok)
		}
		t.Logf("A_450-452 hit=[%d,%d) -> extended [%d,%d)", h.StartFrame, h.EndFrame, es, ee)
	}
	// 对照：正片段不应被延伸命中。
	for _, f := range []string{"A_150.ts"} {
		frames, count, _ := load(f)
		set, _ := BuildMultiAnchorSet(tpl, DefaultMultiAnchorParams())
		h := DetectMultiAnchor(set, frames, count, 25)
		if h.Hit {
			t.Fatalf("%s 不应命中 11s 赌场模板", f)
		}
		_ = fmt.Sprint(count)
	}
}
