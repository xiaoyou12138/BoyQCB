package core

// 网络画像 + 「网络 vs CPU 分离」：同一批候选块走三种链路各测一遍。
//   1) 真实网络（原始 URL）
//   2) 本地无限制重放（纯 CPU 上限）
//   3) 本地限速重放（把网络带宽固定住，看解耦后的网络占比）
//
//	go test ./internal/core -run TestBenchNetProfile -v -timeout 1800s

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

type bxHTTPTiming struct {
	URL      string  `json:"url"`
	Bytes    int     `json:"bytes"`
	DNSMs    float64 `json:"dns_ms"`
	TCPMs    float64 `json:"tcp_ms"`
	TLSMs    float64 `json:"tls_ms"`
	TTFBMs   float64 `json:"ttfb_ms"`
	TotalMs  float64 `json:"total_ms"`
	KBps     float64 `json:"kbps_effective"`
	Redirect int     `json:"hops"`
}

// bxTimedGet 带分段计时的抓取（DNS/TCP/TLS/TTFB/总时长）。
func bxTimedGet(rawurl string) (*bxHTTPTiming, error) {
	tm := &bxHTTPTiming{URL: rawurl}
	var t0, tDNS, tConn, tTLS, tFirst time.Time
	trace := &httptrace.ClientTrace{
		DNSStart:             func(httptrace.DNSStartInfo) { t0 = time.Now() },
		DNSDone:              func(httptrace.DNSDoneInfo) { tDNS = time.Now() },
		ConnectStart:         func(string, string) { tConn = time.Now() },
		ConnectDone:          func(string, string, error) { if tConn.IsZero() { tConn = time.Now() } },
		TLSHandshakeStart:    func() { tTLS = time.Now() },
		TLSHandshakeDone:     func(tls.ConnectionState, error) {},
		GotFirstResponseByte: func() { tFirst = time.Now() },
	}
	cli := &http.Client{Timeout: 60 * time.Second}
	start := time.Now()
	req, err := newReqWithTrace(rawurl, trace)
	if err != nil {
		return nil, err
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body := bxReadAll(resp)
	tm.Bytes = len(body)
	tm.TotalMs = ms(time.Since(start))
	if !tDNS.IsZero() && !t0.IsZero() {
		tm.DNSMs = ms(tDNS.Sub(t0))
	}
	if !tFirst.IsZero() {
		tm.TTFBMs = ms(tFirst.Sub(start))
		if !tConn.IsZero() && tConn.Before(tFirst) {
			tm.TCPMs = ms(tConn.Sub(start))
		}
		if !tTLS.IsZero() {
			tm.TLSMs = ms(tFirst.Sub(tTLS))
		}
	}
	if tm.TotalMs > 0 {
		tm.KBps = float64(len(body)) / 1024 / (tm.TotalMs / 1000)
	}
	return tm, nil
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func TestBenchNetProfile(t *testing.T) {
	if os.Getenv("QCB_BENCH_SKIP_NET") != "" {
		t.Skip("QCB_BENCH_SKIP_NET")
	}
	outDir := bxOut(t, "net")
	rows := []bxHTTPTiming{}

	// 1) 三个片源的 m3u8：主索引 + 子索引
	targets := []string{bxFilmA, bxFilmB,
		"https://cdn.vvvip-plays33.cc/20260902/18947_523b9a21/index.m3u8",
		"https://v15.wsyzym3u8.com/202609/23/0gW1tZLA9S27/video/2000k_1080/hls/index.m3u8",
	}
	for _, u := range targets {
		for i := 0; i < 3; i++ {
			tm, err := bxTimedGet(u)
			if err != nil {
				t.Logf("m3u8 %s 失败: %v", u, err)
				continue
			}
			rows = append(rows, *tm)
			t.Logf("m3u8[%d] bytes=%d ttfb=%.0fms total=%.0fms %.0fKB/s %s", i, tm.Bytes, tm.TTFBMs, tm.TotalMs, tm.KBps, shortURL(u))
			time.Sleep(200 * time.Millisecond)
		}
	}

	// 2) 片源 A 的几个真实片段（含 /redirect/ 跳转）
	c := bxLoadCorpus(t, "A")
	picks := []int{150, 450, 572, 300}
	for _, idx := range picks {
		for _, s := range c.Segs {
			if s.Idx != idx || s.URL == "" {
				continue
			}
			tm, err := bxTimedGet(s.URL)
			if err != nil {
				t.Logf("seg %d 失败: %v", idx, err)
				continue
			}
			rows = append(rows, *tm)
			t.Logf("seg %d bytes=%d ttfb=%.0fms total=%.0fms %.0fKB/s dur=%.2fs", idx, tm.Bytes, tm.TTFBMs, tm.TotalMs, tm.KBps, s.Dur)
			break
		}
	}
	bxWriteJSON(t, filepath.Join(outDir, "net_profile.json"), rows)

	// 3) 网络 vs CPU 分离：用本地重放跑同一个 detectRangeAds
	tplPath := filepath.Join(bxOut(t, "ledger"), "template_filmA.json")
	var tpl AdTemplate
	if err := jsonUnmarshalFile(tplPath, &tpl); err != nil {
		t.Fatalf("读模板 %s: %v", tplPath, err)
	}
	srcDir := bxDir(t, "srcA")
	cacheDir := bxDir(t, "cache")
	newP := func() *Parser {
		p := bxParser(t, cacheDir, func(r *bxRules) {
			for i := range r.Sites {
				if r.Sites[i].ID == "xg" {
					r.Sites[i].AdTemplates = []AdTemplate{tpl}
				}
			}
		})
		return p
	}

	// 保留完整片段序列（DISC 结构必须与线上一致，扫描只落在候选短块上）；
	// 已落盘的段指向本地重放服务，未落盘的段保留原 URL（扫描不会碰它们）。
	rawSegs := make([]Segment, 0, len(c.Segs))
	local := make([]bxSeg, 0, len(c.Segs))
	for _, s := range c.Segs {
		rawSegs = append(rawSegs, Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc, DiscPair: s.DiscPair, Name: s.URL})
		local = append(local, s)
	}
	nLocal := 0
	for _, s := range c.Segs {
		if s.File != "" {
			nLocal++
		}
	}
	t.Logf("完整序列 %d 段，其中本地副本 %d 段，候选短块 %d 块", len(rawSegs), nLocal,
		len(shortDiscBlocks(rawSegs, rangeMaxBlockSec)))

	type runRes struct {
		Name     string  `json:"name"`
		Rate     int     `json:"bytes_per_sec"`
		WallMs   float64 `json:"wall_ms"`
		FetchMs  float64 `json:"fetch_ms"`
		DecodeMs float64 `json:"decode_ms"`
		MatchMs  float64 `json:"match_ms"`
		Hits     int     `json:"hits"`
		Trims    int     `json:"trims"`
		Drops    int     `json:"drops"`
	}
	results := []runRes{}

	for _, rate := range []int{0, 4 << 20, 1 << 20} {
		rp := bxStartReplay(t, srcDir, rate)
		plPath := filepath.Join(bxDir(t, "replay"), fmt.Sprintf("playlist_%d.m3u8", rate))
		{
			var sb strings.Builder
			sb.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:18\n#EXT-X-MEDIA-SEQUENCE:0\n")
			for i, s := range local {
				if i > 0 && s.Disc {
					sb.WriteString("#EXT-X-DISCONTINUITY\n")
				}
				u := s.URL
				if s.File != "" {
					u = rp.URL + "/" + s.File
				}
				sb.WriteString(fmt.Sprintf("#EXTINF:%.3f,\n%s\n", s.Dur, u))
			}
			sb.WriteString("#EXT-X-ENDLIST\n")
			if err := os.WriteFile(plPath, []byte(sb.String()), 0644); err != nil {
				t.Fatalf("write playlist: %v", err)
			}
		}
		content := string(mustRead(t, plPath))
		segsLocal, _ := ParseSegments(content)
		p := newP()
		tracePath := filepath.Join(bxOut(t, "net"), fmt.Sprintf("trace_replay_%d.jsonl", rate))
		_ = os.Remove(tracePath)
		if err := TraceInit(tracePath); err != nil {
			t.Fatalf("trace: %v", err)
		}
		TraceSetTrace(fmt.Sprintf("replay-%d", rate))
		st := time.Now()
		rr := p.detectRangeAds(segsLocal, p.FindSite(bxFilmA), rp.URL+"/")
		wall := time.Since(st)
		TraceClose()
		recs := bxLoadTrace(t, tracePath)
		agg := bxAggregate(recs)
		res := runRes{Name: fmt.Sprintf("replay_%s", humanRate(rate)), Rate: rate,
			WallMs: ms(wall), FetchMs: agg["readRangeBlock.fetch"].SumMs,
			DecodeMs: agg["readRangeBlock.decode"].SumMs, MatchMs: agg["MatchAdTemplate"].SumMs}
		if rr != nil {
			res.Hits = len(rr.RangeHits)
			res.Trims = len(rr.Trims)
			res.Drops = len(rr.Drops)
		}
		results = append(results, res)
		t.Logf("%-18s wall=%7.0fms fetch=%7.0fms decode=%7.0fms match=%6.1fms hits=%d trims=%d drops=%d",
			res.Name, res.WallMs, res.FetchMs, res.DecodeMs, res.MatchMs, res.Hits, res.Trims, res.Drops)
	}

	// 4) 真实网络同一工作集（对照）
	{
		p := newP()
		tracePath := filepath.Join(bxOut(t, "net"), "trace_real.jsonl")
		_ = os.Remove(tracePath)
		if err := TraceInit(tracePath); err != nil {
			t.Fatalf("trace: %v", err)
		}
		TraceSetTrace("real-net")
		st := time.Now()
		rr := p.detectRangeAds(rawSegs, p.FindSite(bxFilmA), c.Base)
		wall := time.Since(st)
		TraceClose()
		recs := bxLoadTrace(t, tracePath)
		agg := bxAggregate(recs)
		res := runRes{Name: "real-network", WallMs: ms(wall),
			FetchMs: agg["readRangeBlock.fetch"].SumMs, DecodeMs: agg["readRangeBlock.decode"].SumMs,
			MatchMs: agg["MatchAdTemplate"].SumMs}
		if rr != nil {
			res.Hits = len(rr.RangeHits)
			res.Trims = len(rr.Trims)
			res.Drops = len(rr.Drops)
		}
		results = append(results, res)
		t.Logf("%-18s wall=%7.0fms fetch=%7.0fms decode=%7.0fms match=%6.1fms hits=%d trims=%d drops=%d",
			res.Name, res.WallMs, res.FetchMs, res.DecodeMs, res.MatchMs, res.Hits, res.Trims, res.Drops)
	}

	sort.Slice(results, func(i, j int) bool { return results[i].Rate < results[j].Rate })
	bxWriteJSON(t, filepath.Join(bxOut(t, "net"), "replay_vs_real.json"), results)
}

func humanRate(bps int) string {
	if bps <= 0 {
		return "unthrottled"
	}
	return fmt.Sprintf("%dMbps", bps*8/1000000)
}

func shortURL(u string) string {
	if len(u) <= 60 {
		return u
	}
	return u[:57] + "..."
}
