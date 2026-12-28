package core

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// 真实样本探针：把本地抓到的四条片源（A/B/C 两个插播位 + D 两个插播位）喂给
// 「跨插播位重复素材」定界，打印每段的判定，用于人工核对边界。
func TestCueSelfSupProbeRealPods(t *testing.T) {
	type kase struct {
		name string
		dir  string
		pods [][2]int
		durs map[int]float64
	}
	cases := []kase{
		{"A-52233", filepath.Join("..", "..", "work", "cue30", "a52233"), [][2]int{{150, 151}, {450, 452}},
			map[int]float64{150: 9.983, 151: 17.74, 450: 12.223, 451: 4.799, 452: 10.495}},
		{"B-52234", filepath.Join("..", "..", "work", "cue30", "b52234"), [][2]int{{150, 152}, {451, 452}},
			map[int]float64{150: 10.783, 151: 4.672, 152: 12.074, 451: 14.103, 452: 13.839}},
		{"C-53376", filepath.Join("..", "..", "work", "cue30", "c53376"), [][2]int{{150, 151}, {450, 452}},
			map[int]float64{150: 14.063, 151: 13.909, 450: 10.783, 451: 5.912, 452: 7.848}},
		{"D-60785", filepath.Join("..", "..", "work", "cue30", "p60785"), [][2]int{{150, 154}, {455, 459}},
			map[int]float64{150: 6.88, 151: 3.44, 152: 2.76, 153: 5.76, 154: 0.92,
				455: 6.88, 456: 3.44, 457: 2.76, 458: 5.76, 459: 0.92}},
		{"E-53551", cueFixtureDir(t, "e1"), [][2]int{{150, 152}, {451, 453}},
			map[int]float64{150: 15.383, 151: 4.578, 152: 7.872, 451: 9.023, 452: 4.26, 453: 14.466}},
		{"F-53544", cueFixtureDir(t, "f1"), [][2]int{{150, 151}, {450, 452}},
			map[int]float64{150: 13.181, 151: 15.04, 450: 8.021, 451: 4.144, 452: 14.485}},
	}
	p := newCueTestParser(t)
	for _, c := range cases {
		if _, err := os.Stat(c.dir); err != nil {
			t.Logf("%s: 缺少样本目录 %s（跳过）", c.name, c.dir)
			continue
		}
		srv := httptest.NewServer(http.FileServer(http.Dir(c.dir)))
		maxIdx := 0
		for _, pod := range c.pods {
			if pod[1] > maxIdx {
				maxIdx = pod[1]
			}
		}
		segs := make([]Segment, maxIdx+2)
		for i := 1; i <= maxIdx+2; i++ {
			segs[i-1] = Segment{Idx: i, Dur: 4, Name: "missing.ts"}
		}
		idxs := make([]int, 0, len(c.durs))
		for idx := range c.durs {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		for _, idx := range idxs {
			segs[idx-1] = Segment{Idx: idx, Dur: c.durs[idx], Name: fmt.Sprintf("%04d.ts", idx)}
		}
		res := p.refineCuePods(segs, c.pods, srv.URL)
		srv.Close()
		if res == nil {
			t.Logf("%s: 无结果", c.name)
			continue
		}
		t.Logf("%s: compared=%v", c.name, res.Compared)
		for _, idx := range res.Compared {
			line := fmt.Sprintf("  seg %d dur=%.2f adFrac=%.2f", idx, c.durs[idx], res.AdFrac[idx])
			if tr, ok := res.Trims[idx]; ok {
				line += fmt.Sprintf(" TRIM keep=[%.2fs,%.2fs) frames=%d/%d",
					float64(tr.StartFrame)/tr.FPS, float64(tr.EndFrame)/tr.FPS, tr.EndFrame-tr.StartFrame, tr.TotalFrame)
			}
			if containsInt(res.Drops, idx) {
				line += " DROP"
			}
			t.Log(line)
		}
		for _, w := range res.Warnings {
			t.Logf("  warn: %s", w)
		}
	}
}

func containsInt(v []int, x int) bool {
	for _, e := range v {
		if e == x {
			return true
		}
	}
	return false
}
