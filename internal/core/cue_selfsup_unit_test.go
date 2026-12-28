package core

import (
	"testing"
)

// ---- 新规则（跨插播位重复素材）的纯函数单测：不依赖网络/ffmpeg ----

// patternFrame 造一帧「有纹理」的合成灰度图：同 seed 完全一致，不同 seed 差异很大。
func patternFrame(seed int) []byte {
	f := make([]byte, cueTrimW*cueTrimH)
	for i := range f {
		f[i] = byte((i*7 + seed*37) % 200)
	}
	return f
}

// 两个序列里同一段素材（帧内容一致）应被识别成一段连续重复。
func TestCueRepeatRunsFindsSharedMaterial(t *testing.T) {
	ad := make([][]byte, 30)
	for i := range ad {
		ad[i] = patternFrame(100 + i)
	}
	mainA := make([][]byte, 20)
	for i := range mainA {
		mainA[i] = patternFrame(300 + i)
	}
	// a = 正片10 + 广告30 + 正片10；b = 广告30 + 正片5
	a := append(append(append([][]byte{}, mainA[:10]...), ad...), mainA[10:]...)
	b := append(append([][]byte{}, ad...), mainA[:5]...)
	runs := cueRepeatRuns(a, b)
	if len(runs) != 1 {
		t.Fatalf("期望 1 段重复素材，实际 %d: %v", len(runs), runs)
	}
	r := runs[0]
	if r[0] != 10 || r[1] != 40 {
		t.Fatalf("a 侧区间应为 [10,40)，实际 %v", r[:2])
	}
	if r[2] != 0 || r[3] != 30 {
		t.Fatalf("b 侧区间应为 [0,30)，实际 %v", r[2:])
	}
}

// 正片互不相似时不得产生重复区间（避免把正片当广告）。
func TestCueRepeatRunsNoFalsePositive(t *testing.T) {
	a := make([][]byte, 40)
	b := make([][]byte, 40)
	for i := range a {
		a[i] = patternFrame(10 + i*3)
		b[i] = patternFrame(600 + i*5)
	}
	if runs := cueRepeatRuns(a, b); len(runs) != 0 {
		t.Fatalf("不相关画面不应判成重复素材: %v", runs)
	}
}

// 纯黑/淡入淡出这类平坦帧彼此天然相似，不能据此判成「重复素材」。
func TestCueRepeatRunsIgnoresFlatFrames(t *testing.T) {
	a := make([][]byte, 40)
	b := make([][]byte, 40)
	flat := make([]byte, cueTrimW*cueTrimH) // 全 0
	for i := range a {
		a[i] = flat
		b[i] = flat
	}
	if runs := cueRepeatRuns(a, b); len(runs) != 0 {
		t.Fatalf("平坦帧不应构成重复素材: %v", runs)
	}
}

// 短于阈值的零星帧匹配不能构成「素材」（防止 1-2 帧巧合）。
func TestCueRepeatRunsIgnoresShortFlashes(t *testing.T) {
	a := make([][]byte, 40)
	b := make([][]byte, 40)
	for i := range a {
		a[i] = patternFrame(10 + i*3)
		b[i] = patternFrame(600 + i*5)
	}
	for k := 0; k < 5; k++ {
		b[k+10] = a[20+k]
	}
	if runs := cueRepeatRuns(a, b); len(runs) != 0 {
		t.Fatalf("5 帧巧合不应构成重复素材（阈值 %d 帧）: %v", cueSSRunFrames, runs)
	}
}

func TestFrameRunsMergesAndDropsSpecks(t *testing.T) {
	flags := make([]bool, 100)
	for i := 10; i < 40; i++ {
		flags[i] = true
	}
	flags[60] = true // 1 帧噪声，应被丢掉
	runs := frameRuns(flags, 25)
	if len(runs) != 1 || runs[0][0] != 10 || runs[0][1] != 40 {
		t.Fatalf("期望只有 [10,40)，实际 %v", runs)
	}
}

// 段首/段尾广告要分别保留后缀/前缀，中间广告保守整段保留。
func TestCueSelfSupDecide(t *testing.T) {
	seg := Segment{Idx: 1, Dur: 10, Name: "a.ts"}
	cases := []struct {
		name  string
		flags []bool
		want  string
	}{
		{"整段广告", allTrue(250), "drop"},
		{"广告在段首", headTrue(50, 250), "trim"},
		{"广告在段尾", tailTrue(200, 250), "trim"},
		{"广告在中间", midTrue(80, 170, 250), "keep"},
	}
	for _, c := range cases {
		trim, drop, warn := decideCueSegment(c.flags, 25, seg, "http://x/")
		got := "keep"
		switch {
		case drop:
			got = "drop"
		case trim != nil:
			got = "trim"
		}
		if got != c.want {
			t.Fatalf("%s: 期望 %s，实际 %s（warn=%q trim=%+v）", c.name, c.want, got, warn, trim)
		}
		if got == "keep" && warn == "" {
			t.Fatalf("%s: 保守保留时应给出原因", c.name)
		}
	}
}

func allTrue(n int) []bool {
	f := make([]bool, n)
	for i := range f {
		f[i] = true
	}
	return f
}

func headTrue(k, n int) []bool {
	f := make([]bool, n)
	for i := 0; i < k; i++ {
		f[i] = true
	}
	return f
}

func tailTrue(from, n int) []bool {
	f := make([]bool, n)
	for i := from; i < n; i++ {
		f[i] = true
	}
	return f
}

func midTrue(from, to, n int) []bool {
	f := make([]bool, n)
	for i := from; i < to; i++ {
		f[i] = true
	}
	return f
}

// 边界吸附到视频硬切点：切点在 33 帧，标记只到 31 帧 → 应补到 33；标记从 36 帧开始 → 应回到 33。
func TestSnapCueToCuts(t *testing.T) {
	const cut = 33
	// 尾侧：0..32 是广告（同画面），33 起是正片（同画面），硬切在 33；只标了 [30,31)，应外扩到 33
	adThenDrama := make([][]byte, 60)
	for i := 0; i < cut; i++ {
		adThenDrama[i] = patternFrame(999)
	}
	for i := cut; i < len(adThenDrama); i++ {
		adThenDrama[i] = patternFrame(10)
	}
	flags := make([]bool, 60)
	flags[30] = true
	snapCueToCuts(adThenDrama, flags)
	for i := 30; i < cut; i++ {
		if !flags[i] {
			t.Fatalf("尾侧应从 30 外扩到切点 %d（帧 %d 未标）", cut, i)
		}
	}
	for i := cut; i < 60; i++ {
		if flags[i] {
			t.Fatalf("尾侧吸附不应把正片帧 %d 标成广告", i)
		}
	}
	// 首侧：0..32 是正片（同画面），33 起是广告（同画面），硬切在 33；只标了 [36,40)，应回到切点 33
	dramaThenAd := make([][]byte, 60)
	for i := 0; i < cut; i++ {
		dramaThenAd[i] = patternFrame(10)
	}
	for i := cut; i < len(dramaThenAd); i++ {
		dramaThenAd[i] = patternFrame(999)
	}
	flags2 := make([]bool, 60)
	for i := 36; i < 40; i++ {
		flags2[i] = true
	}
	snapCueToCuts(dramaThenAd, flags2)
	for i := cut; i < 40; i++ {
		if !flags2[i] {
			t.Fatalf("首侧应从切点 %d 开始标广告", cut)
		}
	}
	for i := 0; i < cut; i++ {
		if flags2[i] {
			t.Fatalf("首侧不应把正片帧 %d 标成广告", i)
		}
	}
}

// 同一插播位内，两段已确认广告之间的短空档（素材轮换对不上）按广告补齐；
// 超过上限的空档不补（保守，避免把正片标成广告）。
func TestFillCuePodGaps(t *testing.T) {
	g1 := &cueGram{Idx: 1, FPS: 25, Frames: make([][]byte, 40)}
	g2 := &cueGram{Idx: 2, FPS: 25, Frames: make([][]byte, 40)}
	for i := range g1.Frames {
		g1.Frames[i] = patternFrame(i)
	}
	for i := range g2.Frames {
		g2.Frames[i] = patternFrame(i)
	}
	pods := [][]*cueGram{{g1, g2}}
	flags := map[int][]bool{1: make([]bool, 40), 2: make([]bool, 40)}
	// g1 尾部 5 帧广告，g2 从第 8 帧起广告 → 空档 = g2 的前 8 帧 ≤ 150，应补齐
	for i := 35; i < 40; i++ {
		flags[1][i] = true
	}
	for i := 8; i < 40; i++ {
		flags[2][i] = true
	}
	fillCuePodGaps(pods, flags)
	for i := 0; i < 35; i++ {
		if flags[1][i] {
			t.Fatalf("g1 帧 %d 在首段广告之前，不应被标成广告", i)
		}
	}
	for i := 0; i < 40; i++ {
		if !flags[2][i] {
			t.Fatalf("g2 帧 %d 属于两段广告之间的空档，应被补齐为广告", i)
		}
	}

	// 大空档（> cueSSGapFillMax）不补
	g3 := &cueGram{Idx: 3, FPS: 25, Frames: make([][]byte, 300)}
	g4 := &cueGram{Idx: 4, FPS: 25, Frames: make([][]byte, 40)}
	for i := range g3.Frames {
		g3.Frames[i] = patternFrame(i)
	}
	for i := range g4.Frames {
		g4.Frames[i] = patternFrame(i)
	}
	pods2 := [][]*cueGram{{g3, g4}}
	flags2 := map[int][]bool{3: make([]bool, 300), 4: make([]bool, 40)}
	flags2[3][10] = true
	flags2[4][20] = true
	fillCuePodGaps(pods2, flags2)
	if flags2[3][100] || flags2[4][10] {
		t.Fatalf("大空档不应被补齐")
	}
}
