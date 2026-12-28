package core

import "testing"

// cueSegs 按「基准 4 秒 + 指定覆盖」造片段序列，discAt 里的下标标记「该片段前有 DISCONTINUITY」
func cueSegs(n int, discAt []int, over map[int]float64) []Segment {
	d := map[int]bool{}
	for _, i := range discAt {
		d[i] = true
	}
	out := make([]Segment, n)
	for i := 0; i < n; i++ {
		dur := 4.0
		if v, ok := over[i]; ok {
			dur = v
		}
		out[i] = Segment{Idx: i + 1, Dur: dur, Disc: d[i], Name: "x.ts"}
	}
	return out
}

// xgplay17（52233）实测形状：两个 cue 各自 2 片 / 3 片短块，起止秒逐片漂移 597.7 / 1818.1
func TestCueBlockXgplay17(t *testing.T) {
	segs := cueSegs(553, []int{0, 149, 151, 307, 339, 449, 452},
		map[int]float64{149: 10.0, 150: 17.74, 449: 12.223, 450: 4.799, 451: 10.495})
	hits := FindAdsByCueBlock(segs, []float64{600, 1820}, 8, 35, 5)
	want := [][2]int{{150, 151}, {450, 452}}
	if len(hits) != len(want) {
		t.Fatalf("hits=%v want=%v", hits, want)
	}
	for i := range want {
		if hits[i] != want[i] {
			t.Fatalf("hits=%v want=%v", hits, want)
		}
	}
}

// xgplay20（60785, 3000k/hls）：每 5 片一个 DISCONTINUITY，插播被拆成 3 片块 + 2 片块，
// 且 cue 前的 4 片块（正片）就在窗口里——不得被并进来
func TestCueBlockXgplay20SplitBlocks(t *testing.T) {
	disc := []int{}
	for i := 0; i <= 145; i += 5 {
		disc = append(disc, i)
	}
	// 插播把常规 5 片块切开：145-148 / 149-151 / 152-153 / 154-158 ...
	disc = append(disc, 149, 152, 154)
	for i := 159; i < 200; i += 5 {
		disc = append(disc, i)
	}
	over := map[int]float64{
		149: 6.88, 150: 3.44, 151: 2.76, // 3 片块
		152: 5.76, 153: 0.92, // 2 片块（同一处插播的后续）
	}
	segs := cueSegs(200, disc, over)
	hits := FindAdsByCueBlock(segs, []float64{600}, 8, 35, 5)
	want := [][2]int{{150, 154}}
	if len(hits) != 1 || hits[0] != want[0] {
		t.Fatalf("hits=%v want=%v", hits, want)
	}
}

// cue 落在长正片块内（这一处没有独立插播块）时不得误删
func TestCueBlockNoInsertion(t *testing.T) {
	segs := cueSegs(400, []int{0, 300}, nil)
	if hits := FindAdsByCueBlock(segs, []float64{600, 1300}, 8, 35, 5); len(hits) != 0 {
		t.Fatalf("不应命中，得到 %v", hits)
	}
}

// 未配置 cue 时不做任何判定（避免空配置误删）
func TestCueBlockNoCues(t *testing.T) {
	segs := cueSegs(100, []int{0, 10}, nil)
	if hits := FindAdsByCueBlock(segs, nil, 0, 0, 0); len(hits) != 0 {
		t.Fatalf("无 cue 不应命中，得到 %v", hits)
	}
}
