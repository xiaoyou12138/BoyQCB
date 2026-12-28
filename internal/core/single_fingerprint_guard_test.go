package core

import (
	"testing"
)

// 52234 实测：这次「段内标记学习」产生的单段时长指纹 [4.67]，按容差 0.05 会在全片命中
// 7 个 4.62–4.72s 的段：17、26、151、383、386、442、519。逐帧核实只 151 是赌场广告，
// 其余 6 个都是正片。本测试锁死：不能把这些正片段整段删除。
//
// 测试数据取自真实 52234 播放列表的分段时长 + 用户实际规则（range.14 运行目录里的 rules.json）。
func TestLearnedSingleSegmentFingerprintDoesNotDropBody(t *testing.T) {
	var durs = []float64{4.0, 4.0, 4.0, 4.0, 4.68, 4.0, 4.0, 4.0, 4.0, 4.64, 4.0, 4.0, 4.0, 4.0, 4.0, 4.0, 4.0, 4.67, 4.0, 4.0}
	// 4.68/4.64/4.67 这三段模拟被 [4.67] 指纹误命中的正片段。
	segs := make([]Segment, 0, len(durs))
	for i, d := range durs {
		segs = append(segs, Segment{Idx: i + 1, Dur: d, Name: "s.ts"})
	}
	site := &Site{ID: "t", DetectMode: "", ParseType: "both",
		Fingerprint: []float64{4.6, 5.533, 0.233}, Fingerprints: [][]float64{{4.67}}}
	p := newTestParser()
	hits := p.detectAds(segs, site, "")
	for _, h := range hits {
		for s := h[0]; s <= h[1]; s++ {
			if s == 5 || s == 10 || s == 18 {
				t.Fatalf("单段指纹 [4.67] 把正片段 #%d 整段误删了：hits=%v", s, hits)
			}
		}
	}
}

// 学习端：单段时长不应被列为可写回的广告指纹。
func TestSingleSegmentNotOfferedAsFingerprint(t *testing.T) {
	if !HasSingleFingerprint([][]float64{{4.67}}) {
		t.Fatal("HasSingleFingerprint 应识别出单段指纹")
	}
	if HasSingleFingerprint([][]float64{{4.6, 5.533, 0.233}}) {
		t.Fatal("3 段指纹不应被判为单段")
	}
	if HasSingleFingerprint(nil) {
		t.Fatal("空列表不应被判为单段")
	}
}
