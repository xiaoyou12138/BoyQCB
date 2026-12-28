package core

import (
	"math"
	"testing"
)

func cueTestSegs(total int, durs map[int]float64) []Segment {
	segs := make([]Segment, total)
	for i := 1; i <= total; i++ {
		segs[i-1] = Segment{Idx: i, Dur: 4, Name: "missing.ts"}
	}
	for idx, d := range durs {
		segs[idx-1] = Segment{Idx: idx, Dur: d, Name: itoa4(idx) + ".ts"}
	}
	return segs
}

func cueTrimBounds(t *testing.T, res *cueSelfSupResult, idx int, wantStart, wantEnd float64) {
	t.Helper()
	tr, ok := res.Trims[idx]
	if !ok {
		var ks []int
		for k := range res.Trims {
			ks = append(ks, k)
		}
		t.Fatalf("第 %d 段应被裁剪，实际 trims=%v drops=%v warn=%v", idx, ks, res.Drops, res.Warnings)
	}
	gs, ge := float64(tr.StartFrame)/tr.FPS, float64(tr.EndFrame)/tr.FPS
	if math.Abs(gs-wantStart) > 0.05 || math.Abs(ge-wantEnd) > 0.05 {
		t.Fatalf("第 %d 段保留 [%.2f, %.2f)，期望 [%.2f, %.2f)", idx, gs, ge, wantStart, wantEnd)
	}
	t.Logf("第 %d 段：保留 [%.2f, %.2f)（%d/%d 帧）", idx, gs, ge, tr.EndFrame-tr.StartFrame, tr.TotalFrame)
}

// 单插播位短片 53627：先用 52233（两插播位、素材 A）自监督把素材写进站点素材库，
// 再用素材库给只有一个插播位的 53627 定界。
func TestCueLibSinglePod53627(t *testing.T) {
	p := newCueTestParser(t)
	// 1) 52233 自监督 → 素材入库
	dirA := cueFixtureDir(t, "a1")
	srvA, _ := cueFixtureServer(t, dirA)
	segsA := cueTestSegs(460, map[int]float64{150: 9.983, 151: 17.74, 450: 12.223, 451: 4.799, 452: 10.495})
	resA := p.refineCuePodsEx(segsA, [][2]int{{150, 151}, {450, 452}}, srvA.URL, "XG")
	if resA == nil || len(resA.Trims) == 0 {
		t.Fatalf("52233 自监督失败")
	}
	lib := p.cueLibLoad("XG")
	if lib == nil || len(lib.Creatives) == 0 {
		t.Fatalf("素材库未写入 %s", cueLibPath(p.Cache.Dir, "XG"))
	}
	t.Logf("素材库: creatives=%d frames=%d", len(lib.Creatives), lib.Creatives[0].FrameCount)

	// 再次自监督同一素材（幂等，不重复建条目）
	_ = p.refineCuePodsEx(segsA, [][2]int{{150, 151}, {450, 452}}, srvA.URL, "XG")
	if lib2 := p.cueLibLoad("XG"); lib2 == nil || len(lib2.Creatives) != 1 {
		t.Fatalf("同一套素材不应重复入库: %d", len(lib2.Creatives))
	}

	// 2) 单插播位 53627：150/151/152 一个插播位
	dirG := cueFixtureDir(t, "g1")
	srvG, _ := cueFixtureServer(t, dirG)
	segsG := cueTestSegs(160, map[int]float64{150: 12.261, 151: 6.16, 152: 7.851})
	resG := p.refineCuePodsEx(segsG, [][2]int{{150, 152}}, srvG.URL, "XG")
	if resG == nil {
		t.Fatalf("素材库未命中 53627")
	}
	cueTrimBounds(t, resG, 150, 0, 4.00)
	cueTrimBounds(t, resG, 152, 5.52, 7.76)
	if !containsInt(resG.Drops, 151) {
		t.Fatalf("151 应整段删除: drops=%v", resG.Drops)
	}
	if _, ok := resG.Trims[151]; ok {
		t.Fatalf("151 不应被裁剪: %+v", resG.Trims[151])
	}
	t.Logf("53627 告警: %v", resG.Warnings)
}

// 素材库没有对应素材（用素材 B 的库去解素材 A 的 53627）→ 保守返回 nil，不删任何段。
func TestCueLibNoMatchConservative(t *testing.T) {
	p := newCueTestParser(t)
	// 53095：两插播位、素材 B → 入库
	dirH := cueFixtureDir(t, "h1")
	srvH, _ := cueFixtureServer(t, dirH)
	segsH := cueTestSegs(470, map[int]float64{150: 16.021, 151: 4.104, 152: 7.851, 451: 11.181, 452: 4.427, 453: 12.035})
	resH := p.refineCuePodsEx(segsH, [][2]int{{150, 152}, {451, 453}}, srvH.URL, "XG")
	if resH == nil || len(resH.Trims) == 0 {
		t.Fatalf("53095 自监督失败")
	}
	// 53627（素材 A）与库（素材 B）不匹配 → nil
	dirG := cueFixtureDir(t, "g1")
	srvG, _ := cueFixtureServer(t, dirG)
	segsG := cueTestSegs(160, map[int]float64{150: 12.261, 151: 6.16, 152: 7.851})
	if res := p.refineCuePodsEx(segsG, [][2]int{{150, 152}}, srvG.URL, "XG"); res != nil {
		t.Fatalf("素材不匹配时应保守保留，实际得到 %+v", res)
	}
}

// 没有素材库（空缓存目录）→ 单插播位返回 nil（原行为：保守保留，不整块删）。
func TestCueLibEmptyNoOp(t *testing.T) {
	p := newCueTestParser(t)
	dirG := cueFixtureDir(t, "g1")
	srvG, _ := cueFixtureServer(t, dirG)
	segsG := cueTestSegs(160, map[int]float64{150: 12.261, 151: 6.16, 152: 7.851})
	if res := p.refineCuePodsEx(segsG, [][2]int{{150, 152}}, srvG.URL, "XG"); res != nil {
		t.Fatalf("空素材库应返回 nil，实际 %+v", res)
	}
}

// 长片 53095（两插播位、27.9s 块）回归：自监督结果逐帧核对过（150/152、451/453 边界硬切）。
func TestCueSelfSupRealPods53095(t *testing.T) {
	dir := cueFixtureDir(t, "h1")
	srv, _ := cueFixtureServer(t, dir)
	p := newCueTestParser(t)
	segs := cueTestSegs(470, map[int]float64{150: 16.021, 151: 4.104, 152: 7.851, 451: 11.181, 452: 4.427, 453: 12.035})
	res := p.refineCuePods(segs, [][2]int{{150, 152}, {451, 453}}, srv.URL)
	if res == nil {
		t.Fatalf("53095 自监督无结果")
	}
	for _, idx := range []int{151, 452} {
		if !containsInt(res.Drops, idx) {
			t.Fatalf("第 %d 段应整段删除: drops=%v", idx, res.Drops)
		}
	}
	cueTrimBounds(t, res, 150, 0, 7.36)
	cueTrimBounds(t, res, 152, 7.12, 7.72)
	cueTrimBounds(t, res, 451, 0, 3.64)
	cueTrimBounds(t, res, 453, 7.96, 11.96)
}
