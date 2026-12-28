package core

import (
	"os"
	"testing"
)

// 近两小时电影（xgplay20 61675）：插播位在约 10 / 30 / 60 / 101 分钟共 4 处，
// 每处由「3 片短块 + 2 片短块」拼成 5 片 19.76s（纯广告，整段删）；
// 播放列表时间起点约 598 / 1817 / 3637 / 6056s，cue_seconds 需要 600/1820/3640/6060 才能全部命中。
func TestCueBlockMovieFourPods61675(t *testing.T) {
	b, err := os.ReadFile("../../benchdata/cuetrim/m61675.m3u8")
	if err != nil {
		t.Skipf("缺少固件: %v", err)
	}
	segs, _ := ParseSegments(string(b))
	if len(segs) != 1938 {
		t.Fatalf("segs=%d want 1938", len(segs))
	}
	hits := FindAdsByCueBlock(segs, []float64{600, 1820, 3640, 6060}, 8, 35, 5)
	want := [][2]int{{150, 154}, {455, 459}, {910, 914}, {1515, 1519}}
	if len(hits) != len(want) {
		t.Fatalf("hits=%v want=%v", hits, want)
	}
	for i := range want {
		if hits[i] != want[i] {
			t.Fatalf("hits=%v want=%v", hits, want)
		}
	}
	// 旧配置只有 600/1820：只能命中前两处，60/101 分钟两处会漏掉（记录此差异，防止回退）
	old := FindAdsByCueBlock(segs, []float64{600, 1820}, 8, 35, 5)
	if len(old) != 2 {
		t.Fatalf("old cues hits=%v want 2", old)
	}
}
