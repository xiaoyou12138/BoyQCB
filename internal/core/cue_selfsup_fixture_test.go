package core

import (
	"math"
	"testing"
)

// 真实固件（benchdata/cuetrim/a1 = 52233 的两个插播位）验证新规则：
//
//	逐帧真值（人工核对 + 用户手标交叉验证）：
//	  pod1 = 150(9.98s) + 151(17.74s)：正片 0-2.6 / 广告（自制剧推广 + 赌场）2.6-22.3 / 正片 22.3-27.7
//	  pod2 = 450(12.22s) + 451(4.80s) + 452(10.50s)：正片 0-4.1 / 广告 4.1-23.7 / 正片 23.7-27.5
//
// 关键要求：**不得删除/裁掉正片**。广告整段（451）丢弃，边界段只裁广告侧。
func TestCueSelfSupRealPods52233(t *testing.T) {
	dir := cueFixtureDir(t, "a1")
	srv, _ := cueFixtureServer(t, dir)
	p := newCueTestParser(t)

	segs := make([]Segment, 460)
	for i := 1; i <= 460; i++ {
		segs[i-1] = Segment{Idx: i, Dur: 4, Name: "missing.ts"}
	}
	durs := map[int]float64{150: 9.983, 151: 17.74, 450: 12.223, 451: 4.799, 452: 10.495}
	for idx, d := range durs {
		segs[idx-1] = Segment{Idx: idx, Dur: d, Name: itoa4(idx) + ".ts"}
	}
	res := p.refineCuePods(segs, [][2]int{{150, 151}, {450, 452}}, srv.URL)
	if res == nil {
		t.Fatalf("定界无结果")
	}

	// 451 整段广告 → 必须整段丢弃
	if !containsInt(res.Drops, 451) {
		t.Fatalf("451 段整段是广告，应该整段丢弃；drops=%v", res.Drops)
	}
	// 边界段必须是「裁剪」而不是整段删除（删整段会连正片一起没）
	for _, idx := range []int{150, 151, 450, 452} {
		if containsInt(res.Drops, idx) {
			t.Fatalf("第 %d 段含正片，不应整段删除", idx)
		}
		tr, ok := res.Trims[idx]
		if !ok {
			t.Fatalf("第 %d 段含广告，应被裁剪", idx)
		}
		if tr.TotalFrame <= 0 || tr.EndFrame <= tr.StartFrame {
			t.Fatalf("第 %d 段裁剪区间异常: %+v", idx, tr)
		}
	}

	// 边界秒数（容差 0.6s）
	check := func(idx int, wantStart, wantEnd float64) {
		tr := res.Trims[idx]
		gotStart := float64(tr.StartFrame) / tr.FPS
		gotEnd := float64(tr.EndFrame) / tr.FPS
		if math.Abs(gotStart-wantStart) > 0.6 || math.Abs(gotEnd-wantEnd) > 0.6 {
			t.Fatalf("第 %d 段保留 [%.2f, %.2f)，期望 [%.2f, %.2f)",
				idx, gotStart, gotEnd, wantStart, wantEnd)
		}
		t.Logf("第 %d 段：保留 [%.2f, %.2f)（%d/%d 帧）", idx, gotStart, gotEnd,
			tr.EndFrame-tr.StartFrame, tr.TotalFrame)
	}
	check(150, 0, 2.6)
	check(151, 12.3, 17.74)
	check(450, 0, 4.1)
	check(452, 6.7, 10.5)
}

func itoa4(v int) string {
	// 4 位零填充（150 → "0150"）
	b := []byte{'0', '0', '0', '0'}
	for i := 3; i >= 0 && v > 0; i-- {
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b)
}

// 真实固件（benchdata/cuetrim/e1 = 53551 的两个插播位）验证 v2 规则：
//
//	逐帧真值：
//	  pod1 = 150(15.38s) + 151(4.58s) + 152(7.87s)：正片 0-5.32 / 广告 5.32-25.28 / 正片 25.28-27.83
//	  pod2 = 451(9.02s) + 452(4.26s) + 453(14.47s)：正片 0-2.92 / 广告 2.92-22.84 / 正片 22.84-27.75
//
// 关键点：
//   - 150 段 5.32s 是硬切（正片→广告），保留 [0,5.32) 一帧广告都不能多留；
//   - 451 段 2.92s 是硬切，保留 [0,2.92)；
//   - 151 / 452 整段是广告（452 末尾 6 帧子素材轮换对不上，靠同插播位空档补齐判出）→ 整段丢弃。
func TestCueSelfSupRealPods53551(t *testing.T) {
	dir := cueFixtureDir(t, "e1")
	srv, _ := cueFixtureServer(t, dir)
	p := newCueTestParser(t)
	segs := make([]Segment, 470)
	for i := 1; i <= 470; i++ {
		segs[i-1] = Segment{Idx: i, Dur: 4, Name: "missing.ts"}
	}
	durs := map[int]float64{150: 15.383, 151: 4.578, 152: 7.872, 451: 9.023, 452: 4.26, 453: 14.466}
	for idx, d := range durs {
		segs[idx-1] = Segment{Idx: idx, Dur: d, Name: itoa4(idx) + ".ts"}
	}
	res := p.refineCuePods(segs, [][2]int{{150, 152}, {451, 453}}, srv.URL)
	if res == nil {
		t.Fatalf("定界无结果")
	}
	for _, idx := range []int{151, 452} {
		if !containsInt(res.Drops, idx) {
			t.Fatalf("第 %d 段整段是广告，应该整段丢弃；drops=%v", idx, res.Drops)
		}
	}
	for _, idx := range []int{150, 152, 451, 453} {
		if containsInt(res.Drops, idx) {
			t.Fatalf("第 %d 段含正片，不应整段删除", idx)
		}
	}
	check := func(idx int, wantStart, wantEnd float64) {
		tr, ok := res.Trims[idx]
		if !ok {
			t.Fatalf("第 %d 段含广告，应被裁剪", idx)
		}
		gotStart := float64(tr.StartFrame) / tr.FPS
		gotEnd := float64(tr.EndFrame) / tr.FPS
		if math.Abs(gotStart-wantStart) > 0.05 || math.Abs(gotEnd-wantEnd) > 0.05 {
			t.Fatalf("第 %d 段保留 [%.2f, %.2f)，期望 [%.2f, %.2f)", idx, gotStart, gotEnd, wantStart, wantEnd)
		}
		t.Logf("第 %d 段：保留 [%.2f, %.2f)（%d/%d 帧）", idx, gotStart, gotEnd, tr.EndFrame-tr.StartFrame, tr.TotalFrame)
	}
	check(150, 0, 5.32)
	check(152, 5.28, 7.76)
	check(451, 0, 2.92)
	check(453, 9.56, 14.36)
}

// 真实固件（benchdata/cuetrim/f1 = 53544 的两个插播位）验证：
//
//	pod1 = 150(13.18s) + 151(15.04s)：正片 0-3.80 / 广告 3.80-23.22 / 正片 23.22-28.22
//	pod2 = 450(8.02s) + 451(4.14s) + 452(14.49s)：正片 0-1.84 / 广告 1.84-21.76 / 正片 21.76-26.65
//
// 该片 450 段（插播位首段）源站返回带 77 字节 PNG 前缀的 TS；未剥前缀时 ffmpeg 解出 0 帧、
// 450 被当成缺段，导致整条插播位判错（150 被保留到 9.6s，广告留在净化流里）。
func TestCueSelfSupRealPods53544(t *testing.T) {
	dir := cueFixtureDir(t, "f1")
	srv, _ := cueFixtureServer(t, dir)
	p := newCueTestParser(t)
	segs := make([]Segment, 470)
	for i := 1; i <= 470; i++ {
		segs[i-1] = Segment{Idx: i, Dur: 4, Name: "missing.ts"}
	}
	durs := map[int]float64{150: 13.181, 151: 15.04, 450: 8.021, 451: 4.144, 452: 14.485}
	for idx, d := range durs {
		segs[idx-1] = Segment{Idx: idx, Dur: d, Name: itoa4(idx) + ".ts"}
	}
	res := p.refineCuePods(segs, [][2]int{{150, 151}, {450, 452}}, srv.URL)
	if res == nil {
		t.Fatalf("定界无结果")
	}
	if !containsInt(res.Drops, 451) {
		t.Fatalf("451 段整段是广告，应该整段丢弃；drops=%v", res.Drops)
	}
	check := func(idx int, wantStart, wantEnd float64) {
		tr, ok := res.Trims[idx]
		if !ok {
			t.Fatalf("第 %d 段应被裁剪", idx)
		}
		gotStart := float64(tr.StartFrame) / tr.FPS
		gotEnd := float64(tr.EndFrame) / tr.FPS
		if math.Abs(gotStart-wantStart) > 0.05 || math.Abs(gotEnd-wantEnd) > 0.05 {
			t.Fatalf("第 %d 段保留 [%.2f, %.2f)，期望 [%.2f, %.2f)", idx, gotStart, gotEnd, wantStart, wantEnd)
		}
		t.Logf("第 %d 段：保留 [%.2f, %.2f)（%d/%d 帧）", idx, gotStart, gotEnd, tr.EndFrame-tr.StartFrame, tr.TotalFrame)
	}
	check(150, 0, 3.80)
	check(151, 10.44, 14.92)
	check(450, 0, 1.84)
	check(452, 9.56, 14.36)
}
