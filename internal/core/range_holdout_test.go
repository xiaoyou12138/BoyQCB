package core

import (
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHoldoutDifferentCreativeDoesNotFalsePositive(t *testing.T) {
	dir := realSampleDir(t)
	for _, n := range []string{"holdout-150.ts", "holdout-151.ts", "holdout-450.ts", "holdout-451.ts", "holdout-452.ts", "holdout-901.ts", "holdout-902.ts", "holdout-903.ts"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Skipf("holdout missing: %v", err)
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()
	train := []LearnRange{
		{Index: 150, Dur: 13.103, Start: 3.92, End: 13.08, URL: srv.URL + "/seg-150.ts", Kind: MarkAd},
		{Index: 151, Dur: 17.02, Start: 0, End: 10.68, URL: srv.URL + "/seg-151.ts", Kind: MarkAd},
	}
	tpls, failures := BuildTemplatesFromRanges(srv.Client(), "test", train, 30*time.Second)
	if len(failures) != 0 || len(tpls) != 1 {
		t.Fatalf("tpl err %v", failures)
	}
	p := &Parser{Client: srv.Client(), UA: "test", Timeout: 30 * time.Second}
	site := &Site{ID: "holdout", AdTemplates: tpls}
	cases := []struct {
		name string
		segs []Segment
	}{
		{"150-151", []Segment{{Idx: 150, Dur: 18.006, Disc: true, Name: "/holdout-150.ts"}, {Idx: 151, Dur: 9.835, Name: "/holdout-151.ts"}}},
		{"450-452", []Segment{{Idx: 450, Dur: 10.232, Disc: true, Name: "/holdout-450.ts"}, {Idx: 451, Dur: 6.362, Name: "/holdout-451.ts"}, {Idx: 452, Dur: 10.027, Name: "/holdout-452.ts"}}},
		{"901-903", []Segment{{Idx: 901, Dur: 10.198, Disc: true, Name: "/holdout-901.ts"}, {Idx: 902, Dur: 6.371, Name: "/holdout-902.ts"}, {Idx: 903, Dur: 10.066, Name: "/holdout-903.ts"}}},
	}
	for _, c := range cases {
		rr := p.detectRangeAds(c.segs, site, srv.URL+"/")
		if rr != nil {
			t.Fatalf("%s: 不同剪辑变体不应被当成同一素材（会误删正片），实际 %+v", c.name, rr)
		}
	}
}

func TestHoldoutFilm2SameCreativeOtherPosition(t *testing.T) {
	dir := realSampleDir(t)
	for _, n := range []string{"holdout-450.ts", "holdout-451.ts", "holdout-452.ts", "holdout-901.ts", "holdout-902.ts", "holdout-903.ts"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Skipf("holdout missing: %v", err)
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()
	// 电影2 第 1 块的 594 帧广告（450 的 100..306、451 全段、452 的 0..199）。
	train := []LearnRange{
		{Index: 450, Dur: 10.232, Start: 3.337, End: 10.210, URL: srv.URL + "/holdout-450.ts", Kind: MarkAd},
		{Index: 451, Dur: 6.362, Start: 0, End: 6.306, URL: srv.URL + "/holdout-451.ts", Kind: MarkAd},
		{Index: 452, Dur: 10.027, Start: 0, End: 6.640, URL: srv.URL + "/holdout-452.ts", Kind: MarkAd},
	}
	tpls, fails := BuildTemplatesFromRanges(srv.Client(), "test", train, 30*time.Second)
	if len(fails) != 0 || len(tpls) != 1 {
		t.Fatalf("train failed: %v", fails)
	}
	tpl := tpls[0]
	if tpl.FrameCount != 594 || tpl.FPS < 29.96 || tpl.FPS > 29.98 {
		t.Fatalf("unexpected template: frames=%d fps=%f", tpl.FrameCount, tpl.FPS)
	}
	p := &Parser{Client: srv.Client(), UA: "test", Timeout: 30 * time.Second}
	site := &Site{ID: "holdout", AdTemplates: tpls}
	segs := []Segment{
		{Idx: 901, Dur: 10.198, Disc: true, Name: "/holdout-901.ts"},
		{Idx: 902, Dur: 6.371, Name: "/holdout-902.ts"},
		{Idx: 903, Dur: 10.066, Name: "/holdout-903.ts"},
	}
	rr := p.detectRangeAds(segs, site, srv.URL+"/")
	if rr == nil || len(rr.Errors) != 0 {
		t.Fatalf("holdout detect failed: %+v", rr)
	}
	t.Logf("holdout ranges=%+v", rr.RangeHits)
	if len(rr.RangeHits) != 3 {
		t.Fatalf("范围数=%d", len(rr.RangeHits))
	}
	total := 0
	for _, r := range rr.RangeHits {
		f0 := int(math.Round(r.Start * tpl.FPS))
		f1 := int(math.Round(r.End * tpl.FPS))
		total += f1 - f0
		t.Logf("#%d [%.3f,%.3f) = %d frames", r.Index, r.Start, r.End, f1-f0)
	}
	if total != 594 {
		t.Fatalf("holdout ad frames=%d want 594", total)
	}
	if len(rr.Trims[901].SourceURL) == 0 || rr.Trims[901].StartFrame != 0 || rr.Trims[901].EndFrame != 100 {
		t.Fatalf("901 trim=%+v", rr.Trims[901])
	}
	if rr.Trims[903].StartFrame == 0 || rr.Trims[903].EndFrame != 300 {
		t.Fatalf("903 trim=%+v", rr.Trims[903])
	}
}

func TestDetectShotCutsRealBoundaries(t *testing.T) {
	dir := realSampleDir(t)
	cases := []struct {
		file string
		dur  float64
		want float64
	}{
		{"seg-150.ts", 13.103, 3.92},
		{"seg-151.ts", 17.020, 10.68},
		{"seg-450.ts", 14.063, 4.00},
	}
	for _, c := range cases {
		raw, err := os.ReadFile(filepath.Join(dir, c.file))
		if err != nil {
			t.Skipf("sample missing: %v", err)
		}
		cuts, err := DetectShotCuts(raw, c.dur)
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		t.Logf("%s cuts=%v", c.file, cuts)
		if len(cuts) < 2 || cuts[0] != 0 {
			t.Fatalf("%s: 端点缺失 %v", c.file, cuts)
		}
		if math.Abs(cuts[len(cuts)-1]-c.dur) > 0.001 {
			t.Fatalf("%s: 末端点 %.3f != %.3f", c.file, cuts[len(cuts)-1], c.dur)
		}
		found := false
		for _, v := range cuts {
			if math.Abs(v-c.want) <= 0.08 {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("%s: 未找到 %.2fs 附近切点: %v", c.file, c.want, cuts)
		}
	}
}
