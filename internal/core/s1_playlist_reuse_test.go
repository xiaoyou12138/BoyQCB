package core

// S1 实验台：证明「复用 ResolvePlaylistOpt 已读回的 pl.Content」与「二次 Fetch(pl.URL)」等价，
// 并量化去掉重复抓取前后的接口耗时（冷未命中 / 重建窗口 / 稳态命中 三种口径分开报）。
//
// 用法：
//
//	go test ./internal/core -run 'TestS1AB' -v -timeout 1800s
//	QCB_S1_LABEL=before|after   产物目录标签（docs/range-clean/bench/s1/<label>/）
//	QCB_S1_RTT_MS=50            本地重放每个请求注入的 RTT（毫秒，默认 50）
//	QCB_S1_ROUNDS=5             每种口径的轮数（默认 5）
//	QCB_S1_NET=1                追加真实网络采样（片源 A/xg）
//	QCB_S1_NET_ROUNDS=3         真实网络每种口径的轮数（默认 3）
//
// 产物：
//   - rows.json / rows.csv   逐轮原始数字（毫秒、请求数、产物 md5）
//   - stats.json             按 (topo, 口径) 聚合的中位数与极差
//   - identity.json          pl.Content 与二次 Fetch 的逐字节比对、扫描键比对
//   - out/<topo>_<口径>_r<轮>.m3u8  净化产物原件（供逐字节 diff）

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------- 计数用的 RoundTripper

type s1Req struct {
	URL    string  `json:"url"`
	Final  string  `json:"final"`
	Status int     `json:"status"`
	Ms     float64 `json:"ms"`
	Err    string  `json:"err,omitempty"`
}

type s1Counter struct {
	base http.RoundTripper
	mu   sync.Mutex
	recs []s1Req
}

func (c *s1Counter) RoundTrip(r *http.Request) (*http.Response, error) {
	st := time.Now()
	resp, err := c.base.RoundTrip(r)
	d := time.Since(st)
	rec := s1Req{URL: r.URL.String(), Ms: float64(d.Microseconds()) / 1000}
	if resp != nil {
		rec.Status = resp.StatusCode
		if resp.Request != nil && resp.Request.URL != nil {
			rec.Final = resp.Request.URL.String()
		}
	}
	if err != nil {
		rec.Err = err.Error()
	}
	c.mu.Lock()
	c.recs = append(c.recs, rec)
	c.mu.Unlock()
	return resp, err
}

func (c *s1Counter) Take() []s1Req {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.recs
	c.recs = nil
	return out
}

// s1WrapCount 把 Parser 的 HTTP 客户端套上计数器（保留原 Transport 的代理选路逻辑）。
func s1WrapCount(p *Parser) *s1Counter {
	c := &s1Counter{base: p.Client.Transport}
	p.Client = &http.Client{Timeout: p.Client.Timeout, Transport: c, CheckRedirect: p.Client.CheckRedirect}
	return c
}

// ---------------------------------------------------------------- 本地重放服务

type s1Route struct {
	Body     string   // 直接返回的正文
	Redirect string   // 非空则 302 到该地址（绝对或相对路径）
	Rotate   []string // 非空则按请求次数轮换正文（模拟会变的活体列表）
	Missing  bool     // 404
}

type s1Server struct {
	URL    string
	delay  time.Duration
	mu     sync.Mutex
	routes map[string]*s1Route
	hits   map[string]int
	total  int
	rot    map[string]int
}

func s1StartServer(t *testing.T, delay time.Duration) *s1Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &s1Server{delay: delay, routes: map[string]*s1Route{}, hits: map[string]int{}, rot: map[string]int{}}
	srv := &http.Server{Handler: http.HandlerFunc(s.serve)}
	go func() { _ = srv.Serve(ln) }()
	s.URL = "http://" + ln.Addr().String()
	t.Cleanup(func() { _ = srv.Close() })
	return s
}

func (s *s1Server) Set(path string, r s1Route) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := r
	s.routes[path] = &cp
}

func (s *s1Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.total++
	s.hits[r.URL.Path]++
	rt := s.routes[r.URL.Path]
	idx := s.rot[r.URL.Path]
	s.rot[r.URL.Path]++
	s.mu.Unlock()

	// 注入 RTT：真实网络的耗时主要花在往返与整份列表传输上，这里按请求数线性叠加。
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	if rt == nil || rt.Missing {
		http.NotFound(w, r)
		return
	}
	if rt.Redirect != "" {
		w.Header().Set("Location", rt.Redirect)
		w.WriteHeader(http.StatusFound)
		return
	}
	body := rt.Body
	if len(rt.Rotate) > 0 {
		body = rt.Rotate[idx%len(rt.Rotate)]
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	_, _ = io.WriteString(w, body)
}

func (s *s1Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total = 0
	s.hits = map[string]int{}
	s.rot = map[string]int{}
}

func (s *s1Server) Hits() (int, map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := map[string]int{}
	for k, v := range s.hits {
		h[k] = v
	}
	return s.total, h
}

// ---------------------------------------------------------------- 播放列表夹具

// s1Media 生成一份确定性的媒体列表：正片块 A(1..40) + 广告块(41..48) + 正片块 B(49..200)。
func s1Media(dir string) string {
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:18\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for i := 1; i <= 200; i++ {
		if i == 41 || i == 49 {
			sb.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		dur := 4.0
		sub := "main"
		if i >= 41 && i <= 48 { // 广告块：不同目录 + 13.1s 典型插播时长
			dur = 13.1
			sub = "ad"
		}
		sb.WriteString(fmt.Sprintf("#EXTINF:%.3f,\n%s/%s/seg%04d.ts\n", dur, dir, sub, i))
	}
	sb.WriteString("#EXT-X-ENDLIST\n")
	return sb.String()
}

// s1Master 生成主索引：三条码率流，第一条即被选中的子索引。
func s1Master(subs ...string) string {
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	res := []string{"1920x1080", "1280x720", "854x480"}
	for i, u := range subs {
		sb.WriteString(fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=%d,RESOLUTION=%s,CODECS=\"avc1.64001f,mp4a.40.2\"\n",
			2000000-i*500000, res[i%len(res)]))
		sb.WriteString(u + "\n")
	}
	return sb.String()
}

// s1Topo 是一套站点形态夹具（对应 ResolvePlaylistOpt 的每条分支）。
type s1Topo struct {
	Name      string
	IndexMode string
	FixedSub  string
	Entry     string // 入口路径（客户端拿到的 link）
	Routes    map[string]s1Route
	// 期望请求数：改前 / 改后（用于回归校验，两个都对不上就报错）
	WantReqBefore int
	WantReqAfter  int
}

func s1Topos() []s1Topo {
	return []s1Topo{
		{
			Name: "single", IndexMode: "single", Entry: "/single.m3u8",
			Routes:        map[string]s1Route{"/single.m3u8": {Body: s1Media("single")}},
			WantReqBefore: 2, WantReqAfter: 1,
		},
		{
			Name: "master_sub", IndexMode: "auto", Entry: "/ms/index.m3u8",
			Routes: map[string]s1Route{
				"/ms/index.m3u8":   {Body: s1Master("sub_hi.m3u8", "sub_mid.m3u8", "sub_low.m3u8")},
				"/ms/sub_hi.m3u8":  {Body: s1Media("ms/hi")},
				"/ms/sub_mid.m3u8": {Body: s1Media("ms/mid")},
				"/ms/sub_low.m3u8": {Body: s1Media("ms/low")},
			},
			WantReqBefore: 3, WantReqAfter: 2,
		},
		{
			// 单条码率的主索引：走「主索引 → 子索引」分支。注意 m3u8.go 的多级下钻条件
			// （len(ParseSegmentsRaw(sc)) == 0）对真实主索引永远不成立——ParseSegments 会把
			// 子索引 URI 行也计成 1 个片段，所以下钻分支实际不可达（见交付说明）。
			Name: "master_1band", IndexMode: "auto", Entry: "/d3/index.m3u8",
			Routes: map[string]s1Route{
				"/d3/index.m3u8": {Body: s1Master("mid.m3u8")},
				"/d3/mid.m3u8":   {Body: s1Media("d3")},
			},
			WantReqBefore: 3, WantReqAfter: 2,
		},
		{
			Name: "fixed", IndexMode: "fixed", FixedSub: "p/sub.m3u8", Entry: "/fx/index.m3u8",
			Routes: map[string]s1Route{
				"/fx/index.m3u8": {Body: s1Master("ignored.m3u8")},
				"/fx/p/sub.m3u8": {Body: s1Media("fx")},
			},
			WantReqBefore: 3, WantReqAfter: 2,
		},
		{
			Name: "sub404_fallback", IndexMode: "auto", Entry: "/x4/index.m3u8",
			Routes: map[string]s1Route{
				"/x4/index.m3u8": {Body: s1Master("gone.m3u8")},
			},
			WantReqBefore: 3, WantReqAfter: 2,
		},
		{
			Name: "redirect", IndexMode: "single", Entry: "/r/index.m3u8",
			Routes: map[string]s1Route{
				"/r/index.m3u8": {Redirect: "/r2/real.m3u8"},
				"/r2/real.m3u8": {Body: s1Media("r2")},
			},
			WantReqBefore: 3, WantReqAfter: 2,
		},
	}
}

// s1SiteFor 构造一个只匹配本地重放地址的站点规则。
func s1SiteFor(topo s1Topo) Site {
	return Site{
		ID: "s1_" + topo.Name, Name: "s1-" + topo.Name,
		URLPrefixes: []string{"127.0.0.1"},
		CacheSubdir: "S1_" + topo.Name,
		IndexMode:   topo.IndexMode,
		DetectMode:  "sequence",
		StreamPick:  "first",
		FixedSub:    topo.FixedSub,
		Enabled:     true,
	}
}

// ---------------------------------------------------------------- 结果结构

type s1Round struct {
	Topo      string   `json:"topo"`
	Mode      string   `json:"mode"`
	Round     int      `json:"round"`
	Ms        float64  `json:"ms"`
	Requests  int      `json:"requests"`
	ReqURLs   []string `json:"req_urls"`
	ReqDetail []string `json:"req_detail"`
	TotalSegs int      `json:"total_segs"`
	AdsSegs   int      `json:"ads_segs"`
	Hits      int      `json:"hits"`
	OutBytes  int      `json:"out_bytes"`
	OutMD5    string   `json:"out_md5"`
	RawMD5    string   `json:"raw_md5"`
	FromCache bool     `json:"from_cache"`
	Err       string   `json:"err,omitempty"`
}

type s1Stat struct {
	N      int     `json:"n"`
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	Mean   float64 `json:"mean"`
}

func s1Stats(v []float64) s1Stat {
	out := s1Stat{N: len(v)}
	if len(v) == 0 {
		return out
	}
	s := append([]float64{}, v...)
	sort.Float64s(s)
	out.Min, out.Max = s[0], s[len(s)-1]
	sum := 0.0
	for _, x := range s {
		sum += x
	}
	out.Mean = sum / float64(len(s))
	if len(s)%2 == 1 {
		out.Median = s[len(s)/2]
	} else {
		out.Median = (s[len(s)/2-1] + s[len(s)/2]) / 2
	}
	return out
}

func s1MD5(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

func s1EnvInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil || n <= 0 {
		return def
	}
	return n
}

// ---------------------------------------------------------------- 主实验

func TestS1AB(t *testing.T) {
	label := strings.TrimSpace(os.Getenv("QCB_S1_LABEL"))
	if label == "" {
		label = "ab"
	}
	rtt := time.Duration(s1EnvInt("QCB_S1_RTT_MS", 50)) * time.Millisecond
	rounds := s1EnvInt("QCB_S1_ROUNDS", 5)
	netRounds := s1EnvInt("QCB_S1_NET_ROUNDS", 3)

	outDir := filepath.Join(bxOut(t, "s1"), label)
	outRun := filepath.Join(outDir, "out")
	if err := os.MkdirAll(outRun, 0755); err != nil {
		t.Fatalf("mkdir %s: %v", outRun, err)
	}
	t.Logf("S1 实验 label=%s 注入RTT=%v 轮数=%d 输出=%s", label, rtt, rounds, outDir)

	srv := s1StartServer(t, rtt)
	topos := s1Topos()
	for _, topo := range topos {
		for p, r := range topo.Routes {
			srv.Set(p, r)
		}
	}

	rows := []s1Round{}
	stats := map[string]any{}
	identity := map[string]any{}
	modes := []string{"cold", "rebuild", "steady"}

	runOne := func(p *Parser, ctr *s1Counter, site *Site, link, cacheBase, topoName, mode string, round int) s1Round {
		cachePath := p.Cache.Path(site.CacheSubdir, CacheKeyForSite(link, site))
		switch mode {
		case "cold": // 冷未命中：整份缓存清空
			_ = os.RemoveAll(p.Cache.Dir)
			_ = os.MkdirAll(p.Cache.Dir, 0755)
		case "rebuild": // 重建窗口：m3u8 缓存被后台重建流程删掉（等价 range_scan.go 的 os.Remove）
			_ = os.Remove(cachePath)
		}
		ctr.Take()
		st := time.Now()
		res, det := p.Clean(link, cacheBase)
		ms := float64(time.Since(st).Microseconds()) / 1000
		recs := ctr.Take()

		r := s1Round{Topo: topoName, Mode: mode, Round: round, Ms: ms, Requests: len(recs)}
		for _, rr := range recs {
			r.ReqURLs = append(r.ReqURLs, strings.TrimPrefix(rr.URL, srv.URL))
			r.ReqDetail = append(r.ReqDetail, fmt.Sprintf("%s %d %.1fms", strings.TrimPrefix(rr.URL, srv.URL), rr.Status, rr.Ms))
		}
		if res != nil && res.Code != 200 {
			r.Err = fmt.Sprintf("code=%d msg=%s", res.Code, res.Msg)
		}
		if det != nil {
			r.TotalSegs, r.AdsSegs, r.Hits, r.FromCache = det.TotalSegs, det.AdsSegs, len(det.Hits), det.FromCache
		}
		if b, err := os.ReadFile(cachePath); err == nil {
			// 本地重放的端口每次随机，净化产物里的绝对地址会把端口带进来；
			// 归一化成一个占位符后再算 md5，才能跨两次运行逐字节比对。
			norm := bytes.ReplaceAll(b, []byte(srv.URL), []byte("{{SRV}}"))
			r.OutBytes, r.RawMD5, r.OutMD5 = len(b), s1MD5(b), s1MD5(norm)
			name := fmt.Sprintf("%s_%s_r%d.m3u8", topoName, mode, round)
			if werr := os.WriteFile(filepath.Join(outRun, name), norm, 0644); werr != nil {
				t.Fatalf("write %s: %v", name, werr)
			}
		} else if !r.FromCache {
			r.Err = strings.TrimSpace(r.Err + " 无净化产物: " + err.Error())
		}
		return r
	}

	for _, topo := range topos {
		site := s1SiteFor(topo)
		cacheDir := filepath.Join(bxRoot(t), "benchdata", "s1", "cache_"+topo.Name)
		p := NewParser(nil, []Site{site}, nil, cacheDir)
		ctr := s1WrapCount(p)
		link := srv.URL + topo.Entry
		cacheBase := "http://local/clean"

		// 身份实验：pl.Content 与二次 Fetch(pl.URL) 逐字节比对
		srv.Reset()
		pl, err := ResolvePlaylistOpt(p.Client, link, p.UA, p.Timeout, site.IndexMode, site.StreamPick, site.FixedSub)
		if err != nil {
			t.Fatalf("%s: resolve: %v", topo.Name, err)
		}
		again, err := Fetch(p.Client, pl.URL, p.UA, p.Timeout)
		if err != nil {
			t.Fatalf("%s: refetch: %v", topo.Name, err)
		}
		keyA := rangeScanKey(link, pl.Content, &site)
		keyB := rangeScanKey(link, again, &site)
		resolveReqs := len(ctr.Take())
		identity[topo.Name] = map[string]any{
			"link":             topo.Entry,
			"pl_url_final":     strings.TrimPrefix(pl.URL, srv.URL),
			"pl_base":          strings.TrimPrefix(pl.Base, srv.URL),
			"content_bytes":    len(pl.Content),
			"refetch_bytes":    len(again),
			"content_md5":      s1MD5([]byte(pl.Content)),
			"refetch_md5":      s1MD5([]byte(again)),
			"byte_identical":   pl.Content == again,
			"scan_key_reuse":   keyA,
			"scan_key_refetch": keyB,
			"scan_key_equal":   keyA == keyB,
			"resolve_requests": resolveReqs,
			"is_single":        pl.IsSingle,
			"master":           pl.Master,
		}
		if pl.Content != again {
			t.Errorf("%s: pl.Content 与二次 Fetch 不一致（%d vs %d 字节）", topo.Name, len(pl.Content), len(again))
		}

		// 三种口径
		for _, mode := range modes {
			if mode == "steady" || mode == "rebuild" {
				_ = runOne(p, ctr, &site, link, cacheBase, topo.Name, "warmup", 0) // 预热，保证缓存/产物就位
			}
			for i := 1; i <= rounds; i++ {
				r := runOne(p, ctr, &site, link, cacheBase, topo.Name, mode, i)
				rows = append(rows, r)
				t.Logf("%-16s %-8s r%d %8.1fms req=%d segs=%d ads=%d md5=%s %s",
					topo.Name, mode, i, r.Ms, r.Requests, r.TotalSegs, r.AdsSegs, s1FirstN(r.OutMD5, 8), r.Err)
			}
		}
	}

	// ---------------------------------------------------------------- 真实网络（可选）
	if os.Getenv("QCB_S1_NET") != "" {
		realCache := filepath.Join(bxRoot(t), "benchdata", "s1", "cache_filmA_real")
		p := bxParser(t, realCache, nil)
		site := p.FindSite(bxFilmA)
		if site == nil {
			t.Fatalf("真实片源 A 未命中站点规则")
		}
		ctr := s1WrapCount(p)
		cacheBase := "http://local/clean"

		pl, err := ResolvePlaylistOpt(p.Client, bxFilmA, p.UA, p.Timeout, site.IndexMode, site.StreamPick, site.FixedSub)
		if err != nil {
			t.Fatalf("真实网络 resolve 失败: %v", err)
		}
		again, err := Fetch(p.Client, pl.URL, p.UA, p.Timeout)
		if err != nil {
			t.Fatalf("真实网络二次 Fetch 失败: %v", err)
		}
		recs := ctr.Take()
		urls := []string{}
		for _, r := range recs {
			urls = append(urls, fmt.Sprintf("%s %d %.0fms", r.URL, r.Status, r.Ms))
		}
		// 已学模板（tpl_725eed23b0ca14a9）参与扫描键，与现网 scans 记录对齐
		tplSite := *site
		if b, rerr := os.ReadFile(filepath.Join(bxRoot(t), "docs", "range-clean", "bench", "ledger", "template_filmA.json")); rerr == nil {
			var tpl AdTemplate
			if jerr := json.Unmarshal(b, &tpl); jerr == nil {
				tplSite.AdTemplates = []AdTemplate{tpl}
			}
		}
		keyA := rangeScanKey(bxFilmA, pl.Content, &tplSite)
		keyB := rangeScanKey(bxFilmA, again, &tplSite)
		scanKeys := []string{}
		if ents, derr := os.ReadDir(filepath.Join(bxRoot(t), "benchdata", "cache", "XG", "scans")); derr == nil {
			for _, e := range ents {
				scanKeys = append(scanKeys, strings.TrimSuffix(e.Name(), ".json"))
			}
		}
		identity["filmA_real"] = map[string]any{
			"link":              bxFilmA,
			"pl_url_final":      pl.URL,
			"content_bytes":     len(pl.Content),
			"refetch_bytes":     len(again),
			"content_md5":       s1MD5([]byte(pl.Content)),
			"refetch_md5":       s1MD5([]byte(again)),
			"byte_identical":    pl.Content == again,
			"scan_key_reuse":    keyA,
			"scan_key_refetch":  keyB,
			"scan_key_equal":    keyA == keyB,
			"on_disk_scan_keys": scanKeys,
			"matches_on_disk":   s1Contains(scanKeys, keyA),
			"resolve_reqs":      urls,
		}
		if pl.Content != again {
			t.Errorf("真实片源: pl.Content 与二次 Fetch 不一致（%d vs %d 字节）", len(pl.Content), len(again))
		}

		for _, mode := range modes {
			if mode != "cold" {
				_ = runOne(p, ctr, site, bxFilmA, cacheBase, "filmA_real", "warmup", 0)
			}
			for i := 1; i <= netRounds; i++ {
				r := runOne(p, ctr, site, bxFilmA, cacheBase, "filmA_real", mode, i)
				rows = append(rows, r)
				t.Logf("%-16s %-8s r%d %8.1fms req=%d segs=%d ads=%d md5=%s %s",
					"filmA_real", mode, i, r.Ms, r.Requests, r.TotalSegs, r.AdsSegs, s1FirstN(r.OutMD5, 8), r.Err)
			}
		}
	}

	// ---------------------------------------------------------------- 聚合与落盘
	for _, key := range s1SortedKeys(rows) {
		ms := []float64{}
		reqs := []float64{}
		md5s := map[string]bool{}
		for _, r := range rows {
			if r.Topo+"|"+r.Mode != key {
				continue
			}
			ms = append(ms, r.Ms)
			reqs = append(reqs, float64(r.Requests))
			if r.OutMD5 != "" {
				md5s[r.OutMD5] = true
			}
		}
		distinct := make([]string, 0, len(md5s))
		for m := range md5s {
			distinct = append(distinct, m)
		}
		sort.Strings(distinct)
		stats[key] = map[string]any{
			"ms":              s1Stats(ms),
			"requests":        s1Stats(reqs),
			"distinct_md5":    distinct,
			"output_stable":   len(distinct) == 1,
			"rounds_recorded": len(ms),
		}
	}

	bxWriteJSON(t, filepath.Join(outDir, "rows.json"), rows)
	bxWriteJSON(t, filepath.Join(outDir, "stats.json"), stats)
	bxWriteJSON(t, filepath.Join(outDir, "identity.json"), identity)

	csv := [][]string{{"topo", "mode", "round", "ms", "requests", "total_segs", "ads_segs", "hits", "out_bytes", "out_md5_norm", "raw_md5", "from_cache", "err"}}
	for _, r := range rows {
		csv = append(csv, []string{r.Topo, r.Mode, fmt.Sprint(r.Round), fmt.Sprintf("%.1f", r.Ms), fmt.Sprint(r.Requests),
			fmt.Sprint(r.TotalSegs), fmt.Sprint(r.AdsSegs), fmt.Sprint(r.Hits), fmt.Sprint(r.OutBytes), r.OutMD5, r.RawMD5,
			fmt.Sprint(r.FromCache), r.Err})
	}
	bxWriteCSV(t, filepath.Join(outDir, "rows.csv"), csv)

	// 期望请求数回归校验（改前/改后各跑一次，命中其一即可）
	for _, topo := range topos {
		v, ok := stats[topo.Name+"|cold"].(map[string]any)
		if !ok {
			continue
		}
		st, ok := v["requests"].(s1Stat)
		if !ok {
			continue
		}
		if int(st.Median) != topo.WantReqBefore && int(st.Median) != topo.WantReqAfter {
			t.Errorf("%s: 冷请求数中位数=%v，期望 %d(改前) 或 %d(改后)", topo.Name, st.Median, topo.WantReqBefore, topo.WantReqAfter)
		}
	}
}

// ---------------------------------------------------------------- 小工具

func s1SortedKeys(rows []s1Round) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, r := range rows {
		k := r.Topo + "|" + r.Mode
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func s1FirstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func s1Contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
