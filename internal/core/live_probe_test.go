package core

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func liveProbeLoadSite(t *testing.T) Site {
	t.Helper()
	b, err := os.ReadFile(os.Getenv("QCB_LIVE_RULES"))
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Sites []Site `json:"sites"`
	}
	if err := json.Unmarshal(b, &root); err != nil {
		t.Fatal(err)
	}
	for _, s := range root.Sites {
		if len(s.AdTemplates) > 0 {
			return s
		}
	}
	t.Fatal("no site with template")
	return Site{}
}

func TestLiveProbeLocalBlocks(t *testing.T) {
	if os.Getenv("QCB_LIVE_PROBE") == "" {
		t.Skip("live probe")
	}
	dir := os.Getenv("QCB_LIVE_DIR")
	plPath := os.Getenv("QCB_LIVE_PLAYLIST")
	raw, err := os.ReadFile(plPath)
	if err != nil {
		t.Fatal(err)
	}
	all, _ := ParseSegments(string(raw))
	byIdx := map[int]Segment{}
	for _, s := range all {
		byIdx[s.Idx] = s
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()
	site := liveProbeLoadSite(t)
	p := &Parser{Client: srv.Client(), UA: "probe", Timeout: 30 * time.Second,
		Cache: &Cache{Dir: t.TempDir(), TTL: time.Hour}}
	for _, rg := range [][2]int{{145, 155}, {150, 152}, {153, 154}, {450, 460}, {455, 457}, {458, 459}, {300, 304}} {
		segs := make([]Segment, 0, rg[1]-rg[0]+1)
		for i := rg[0]; i <= rg[1]; i++ {
			s := byIdx[i]
			s.Name = fmt.Sprintf("seg-%04d.ts", i)
			segs = append(segs, s)
		}
		st := time.Now()
		rr := p.detectRangeAds(segs, &site, srv.URL+"/")
		t.Logf("range %d-%d elapsed=%v rr=%+v", rg[0], rg[1], time.Since(st), rr)
	}
}

func TestLiveProbeLearnAndMatch(t *testing.T) {
	if os.Getenv("QCB_LIVE_LEARN") == "" {
		t.Skip("live learn probe")
	}
	dir := os.Getenv("QCB_LIVE_DIR")
	plPath := os.Getenv("QCB_LIVE_PLAYLIST")
	raw, err := os.ReadFile(plPath)
	if err != nil {
		t.Fatal(err)
	}
	all, _ := ParseSegments(string(raw))
	byIdx := map[int]Segment{}
	for _, s := range all {
		byIdx[s.Idx] = s
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()
	ranges := []LearnRange{}
	for _, i := range []int{150, 151, 152, 153, 154} {
		s := byIdx[i]
		ranges = append(ranges, LearnRange{Index: i, Dur: s.Dur, Start: 0, End: s.Dur,
			URL: fmt.Sprintf("%s/seg-%04d.ts", srv.URL, i), Kind: MarkAd})
	}
	tpls, fails := BuildTemplatesFromRanges(srv.Client(), "probe", ranges, 30*time.Second)
	t.Logf("templates=%d failures=%v", len(tpls), fails)
	if len(tpls) == 0 {
		t.Fatal("no template")
	}
	for _, tpl := range tpls {
		t.Logf("tpl id=%s frames=%d fps=%.3f dur=%.3f samples=%d dense=%d", tpl.ID, tpl.FrameCount, tpl.FPS, tpl.Duration, len(tpl.Samples), len(tpl.Dense))
		if out := os.Getenv("QCB_LIVE_TPL_OUT"); out != "" {
			b, _ := json.Marshal(tpl)
			if err := os.WriteFile(out, b, 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	site := &Site{ID: "liveprobe", CacheSubdir: "liveprobe", AdTemplates: tpls}
	p := &Parser{Client: srv.Client(), UA: "probe", Timeout: 30 * time.Second,
		Cache: &Cache{Dir: t.TempDir(), TTL: time.Hour}}
	for _, rg := range [][2]int{{145, 155}, {150, 152}, {153, 154}, {455, 457}, {458, 459}, {300, 304}} {
		segs := make([]Segment, 0, rg[1]-rg[0]+1)
		for i := rg[0]; i <= rg[1]; i++ {
			s := byIdx[i]
			s.Name = fmt.Sprintf("seg-%04d.ts", i)
			segs = append(segs, s)
		}
		st := time.Now()
		rr := p.detectRangeAds(segs, site, srv.URL+"/")
		t.Logf("range %d-%d elapsed=%v rr=%+v", rg[0], rg[1], time.Since(st), rr)
	}
}

func TestLiveProbeFullPreview(t *testing.T) {
	if os.Getenv("QCB_LIVE_FULL") == "" {
		t.Skip("live full probe")
	}
	site := liveProbeLoadSite(t)
	if p := os.Getenv("QCB_LIVE_TPL_IN"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var tpl AdTemplate
		if err := json.Unmarshal(b, &tpl); err != nil {
			t.Fatal(err)
		}
		site.AdTemplates = []AdTemplate{tpl}
	}
	site.IndexMode = "auto"
	site.FixedSub = ""
	site.URLPrefixes = []string{"svip.xgplay20.com"}
	p := &Parser{Client: &http.Client{Timeout: 30 * time.Second}, UA: "Mozilla/5.0 (Windows NT 10.0; Win64; x64)",
		Timeout: 30 * time.Second, Settings: &Settings{}, Sites: []Site{site},
		Cache: &Cache{Dir: filepath.Join(os.TempDir(), "qcb-live-probe-cache"), TTL: time.Hour}}
	_ = os.RemoveAll(p.Cache.Dir)
	st := time.Now()
	res := p.Preview(os.Getenv("QCB_LIVE_URL"), site.ID)
	t.Logf("elapsed=%v ok=%v msg=%q total=%d ads=%d trimmed=%d hits=%v ranges=%v",
		time.Since(st), res.Ok, res.Msg, res.TotalSegs, res.AdsSegs, res.TrimmedSegs, res.Hits, res.AdRanges)
}
