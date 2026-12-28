package core

// S3 实验台：把「候选块扫描」拆成至多 4 个并发单元（每单元 = 下载本组全部段 + 一次 pipe 解码），
// 并回答三个问题：
//   1. 墙钟降多少？（本文件 TestS3Units，生产 detectRangeAds 全流程）
//   2. 解码产物有没有变？（逐块 Frames 的 md5 与串行基线逐字节比对）
//   3. 并发扫描时 /api/clean 的延迟会不会被污染？（TestS3Isolation，真进程 + 真 HTTP 端点）
//
// 用法：
//
//	go test ./internal/core -run TestS3Units -v -timeout 1800s
//	QCB_S3_LABEL=before|after   产物目录 docs/range-clean/bench/s3/<label>/
//	QCB_S3_FILM=A|B             片源（A=3 个候选块 16 段；B=24 个候选块 ~47MB）
//	QCB_S3_ROUNDS=3
//	QCB_S3_RTT_MS=40            本地重放每个请求注入的往返延迟
//	QCB_S3_BPS=4194304          每条连接下行限速（字节/秒，0=不限速）
//
//	go test ./internal/core -run TestS3Isolation -v -timeout 1800s   # 真进程 + /api/clean p50/p95
//
// 这个文件只依赖「S3 改动前后都存在」的 API，所以补丁反向应用后仍能编译并跑出 before 数字。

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
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------- 可限速 + 可注入 RTT 的本地重放

type s3Replay struct {
	URL      string
	srv      *http.Server
	requests atomic.Int64
	bytes    atomic.Int64
}

// s3StartReplay 在 dir 上起一个静态服务：每个请求先等 rtt（模拟往返），再按 bytesPerSec 限速吐字节。
// 真实网络的耗时主要是「请求数 × RTT + 体积 / 带宽」，这两个旋钮让下载阶段的并发收益可测。
func s3StartReplay(t *testing.T, dir string, rtt time.Duration, bytesPerSec int) *s3Replay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	r := &s3Replay{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		name := strings.TrimPrefix(req.URL.Path, "/")
		if name == "" || strings.Contains(name, "..") {
			http.NotFound(w, req)
			return
		}
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil {
			http.NotFound(w, req)
			return
		}
		defer f.Close()
		if rtt > 0 {
			time.Sleep(rtt)
		}
		st, _ := f.Stat()
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
		w.WriteHeader(200)
		if bytesPerSec <= 0 {
			n, _ := io.Copy(w, f)
			r.requests.Add(1)
			r.bytes.Add(n)
			return
		}
		chunk := 16 << 10
		if chunk > bytesPerSec/20 {
			chunk = bytesPerSec / 20
		}
		if chunk < 1460 {
			chunk = 1460
		}
		buf := make([]byte, chunk)
		perChunk := time.Duration(float64(chunk) / float64(bytesPerSec) * float64(time.Second))
		var total int64
		for {
			n, rerr := f.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					break
				}
				total += int64(n)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				time.Sleep(perChunk)
			}
			if rerr != nil {
				break
			}
		}
		r.requests.Add(1)
		r.bytes.Add(total)
	})
	r.srv = &http.Server{Handler: mux}
	go func() { _ = r.srv.Serve(ln) }()
	r.URL = "http://" + ln.Addr().String()
	t.Cleanup(func() { _ = r.srv.Close() })
	return r
}

func s3EnvStr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// s3Segs 把语料的段换成指向本地重放服务的 Segment（只改下载地址，不改时长/不连续标记）。
func s3Segs(c *bxFilmCorpus, rp *s3Replay) []Segment {
	segs := make([]Segment, len(c.Segs))
	for i, s := range c.Segs {
		segs[i] = Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc, DiscPair: s.DiscPair, Name: s.URL}
		if s.File != "" {
			segs[i].Name = rp.URL + "/" + s.File
		}
	}
	return segs
}

// s3FilmLink 返回片源对应的入口链接（用于 FindSite 选中站点）。
func s3FilmLink(film string) string {
	if film == "B" {
		return bxFilmB
	}
	return bxFilmA
}

// s3SiteID 返回片源对应的站点 ID。
func s3SiteID(film string) string {
	if film == "B" {
		return "wsyzym"
	}
	return "xg"
}

// s3Parser 构造注入了片源 A 模板的隔离 Parser（片源 B 的站点也注入同一模板：
// B 上大概率命中不了广告，但下载+解码的工作量正好用来量并发收益）。
func s3Parser(t *testing.T, film, label string) *Parser {
	return bxParser(t, filepath.Join(bxRoot(t), "benchdata", "s3cache_"+label+"_"+film), func(r *bxRules) {
		for i := range r.Sites {
			if r.Sites[i].ID == s3SiteID(film) {
				r.Sites[i].AdTemplates = []AdTemplate{s2LoadTemplate(t)}
			}
		}
	})
}

// s3TraceAgg 汇总一份 trace 里的 op 计数与总耗时，并统计 readRangeBlock.unit 的最大重叠数
// （= 实测同时运行的并发单元数，用它证明「4 个单元确实同时在跑」而不是名义上开了 4 个）。
func s3TraceAgg(t *testing.T, path string) (map[string]float64, map[string]int, int, int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 trace: %v", err)
	}
	sum := map[string]float64{}
	cnt := map[string]int{}
	type span struct {
		start int64
		dur   int64
	}
	units := []span{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec struct {
			T     int64          `json:"t"`
			Op    string         `json:"op"`
			DurUS int64          `json:"dur_us"`
			Attrs map[string]any `json:"a"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		sum[rec.Op] += float64(rec.DurUS) / 1000
		cnt[rec.Op]++
		if rec.Op == "readRangeBlock.unit" {
			units = append(units, span{start: rec.T, dur: rec.DurUS * 1000})
		}
	}
	// 扫一遍时间轴求最大重叠
	events := make([]struct {
		at int64
		d  int
	}, 0, len(units)*2)
	for _, u := range units {
		events = append(events, struct {
			at int64
			d  int
		}{u.start, 1})
		events = append(events, struct {
			at int64
			d  int
		}{u.start + u.dur, -1})
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].at != events[j].at {
			return events[i].at < events[j].at
		}
		return events[i].d > events[j].d // 同一时刻先加后减，避免边界误判
	})
	cur, peak := 0, 0
	for _, e := range events {
		cur += e.d
		if cur > peak {
			peak = cur
		}
	}
	return sum, cnt, len(units), peak
}

// s3FrameMD5 返回每个候选块解码帧的 md5（逐字节比对的证据）。
func s3FrameMD5(medias []*rangeBlockMedia, errs []error) []map[string]any {
	rows := make([]map[string]any, 0, len(medias))
	for i, m := range medias {
		row := map[string]any{"block": i}
		if i < len(errs) && errs[i] != nil {
			row["err"] = errs[i].Error()
			rows = append(rows, row)
			continue
		}
		if m == nil {
			row["err"] = "nil media"
			rows = append(rows, row)
			continue
		}
		h := md5.Sum(m.Frames)
		row["frames"] = m.FrameCount
		row["fps"] = m.FPS
		row["seg_frames"] = m.SegFrames
		row["md5"] = hex.EncodeToString(h[:])
		rows = append(rows, row)
	}
	return rows
}

// TestS3Units 生产 detectRangeAds 端到端计时 + 解码产物逐字节证据。
func TestS3Units(t *testing.T) {
	label := s3EnvStr("QCB_S3_LABEL", "run")
	film := s3EnvStr("QCB_S3_FILM", "A")
	rounds := s1EnvInt("QCB_S3_ROUNDS", 3)
	rtt := time.Duration(s1EnvInt("QCB_S3_RTT_MS", 40)) * time.Millisecond
	bps := s1EnvInt("QCB_S3_BPS", 4<<20)

	c := bxLoadCorpus(t, film)
	rp := s3StartReplay(t, bxDir(t, "src"+film), rtt, bps)
	segs := s3Segs(c, rp)
	p := s3Parser(t, film, label)
	site := p.FindSite(s3FilmLink(film))
	if site == nil || len(site.AdTemplates) == 0 {
		t.Fatalf("模板未注入（site=%v）", site)
	}
	blocks := shortDiscBlocks(segs, rangeMaxBlockSec)
	outDir := bxOut(t, "s3", label)

	// ---- 帧级证据：直接调生产 readRangeBlocks（= 扫描里「下载 + 解码」这一步）
	fmStart := time.Now()
	medias, errs := p.readRangeBlocks(segs, blocks, rp.URL+"/", "")
	frameWall := float64(time.Since(fmStart).Microseconds()) / 1000
	frames := s3FrameMD5(medias, errs)
	frameBytes := 0
	for _, m := range medias {
		if m != nil {
			frameBytes += len(m.Frames)
		}
	}
	t.Logf("[%s/%s] 候选块 %d 个；readRangeBlocks wall=%.1fms 帧字节=%d", label, film, len(blocks), frameWall, frameBytes)
	for i, row := range frames {
		t.Logf("  块%d frames=%v md5=%v", i, row["frames"], row["md5"])
	}

	// ---- 端到端：detectRangeAds（含抓取、解码、模板匹配），每轮单独 trace
	rows := []map[string]any{}
	for r := 1; r <= rounds; r++ {
		tracePath := filepath.Join(outDir, fmt.Sprintf("trace_%s_%s_r%d.jsonl", label, film, r))
		_ = os.Remove(tracePath)
		if err := TraceInit(tracePath); err != nil {
			t.Fatalf("trace: %v", err)
		}
		TraceSetTrace(fmt.Sprintf("s3-%s-%s-r%d", label, film, r))
		st := time.Now()
		rr := p.detectRangeAds(segs, site, rp.URL+"/")
		wall := float64(time.Since(st).Microseconds()) / 1000
		TraceClose()

		sum, cnt, unitSpans, peak := s3TraceAgg(t, tracePath)
		row := map[string]any{
			"label": label, "film": film, "round": r, "wall_ms": wall,
			"fetch_ms": sum["readRangeBlock.fetch"], "tsprobe_ms": sum["readRangeBlock.tsProbe"],
			"decode_ms": sum["readRangeBlock.decode"], "match_ms": sum["MatchAdTemplate"],
			"fetch_calls": cnt["readRangeBlock.fetch"], "decode_calls": cnt["readRangeBlock.decode"],
			"unit_spans": unitSpans, "unit_peak": peak,
			"result": s2ResultJSON(rr),
			"blocks": len(blocks),
		}
		rows = append(rows, row)
		if rr != nil {
			t.Logf("[%s/%s] r%d wall=%.1fms fetch=%.1f tsprobe=%.1f decode=%.1f 解码调用=%d 单元=%d(峰值 %d) drops=%v hits=%d",
				label, film, r, wall, sum["readRangeBlock.fetch"], sum["readRangeBlock.tsProbe"],
				sum["readRangeBlock.decode"], cnt["readRangeBlock.decode"], unitSpans, peak, rr.Drops, len(rr.RangeHits))
		} else {
			t.Logf("[%s/%s] r%d wall=%.1fms fetch=%.1f decode=%.1f 单元=%d(峰值 %d) 结果=nil",
				label, film, r, wall, sum["readRangeBlock.fetch"], sum["readRangeBlock.decode"], unitSpans, peak)
		}
	}

	walls := make([]float64, 0, len(rows))
	for _, row := range rows {
		walls = append(walls, row["wall_ms"].(float64))
	}
	median := 0.0
	if len(walls) > 0 {
		s := append([]float64{}, walls...)
		sort.Float64s(s)
		median = s[len(s)/2]
	}
	bxWriteJSON(t, filepath.Join(outDir, fmt.Sprintf("units_%s.json", film)), map[string]any{
		"label": label, "film": film, "blocks": len(blocks),
		"rtt_ms": rtt.Milliseconds(), "bps": bps,
		"read_blocks_wall_ms": frameWall,
		"frame_bytes":         frameBytes,
		"frames":              frames,
		"rounds":              rows,
		"median_wall_ms":      median,
	})
	t.Logf("[%s/%s] 墙钟中位数 %.1fms（候选块 %d）→ %s", label, film, median, len(blocks), outDir)
}

// ---------------------------------------------------------------- 真进程 + /api/clean 延迟

func s3Pct(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64{}, v...)
	sort.Float64s(s)
	if p <= 0 {
		return s[0]
	}
	if p >= 100 {
		return s[len(s)-1]
	}
	idx := int(float64(len(s)-1) * p / 100)
	return s[idx]
}

type s3Lat struct {
	durs []float64
}

func (l *s3Lat) add(d time.Duration) { l.durs = append(l.durs, float64(d.Microseconds())/1000) }

func (l *s3Lat) summary() map[string]any {
	if l == nil || len(l.durs) == 0 {
		return map[string]any{"n": 0}
	}
	return map[string]any{
		"n": len(l.durs), "p50": round3(s3Pct(l.durs, 50)), "p95": round3(s3Pct(l.durs, 95)),
		"p99": round3(s3Pct(l.durs, 99)), "max": round3(s3Pct(l.durs, 100)),
		"mean": round3(s3Mean(l.durs)),
	}
}

func s3Mean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

// s3WritePlaylist 写一份指向重放服务的媒体列表（候选短块保留 DISCONTINUITY）。
func s3WritePlaylist(t *testing.T, path, baseURL string, c *bxFilmCorpus) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:18\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for i, s := range c.Segs {
		if i > 0 && s.Disc {
			sb.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		sb.WriteString(fmt.Sprintf("#EXTINF:%.3f,\n%s/%s\n", s.Dur, strings.TrimRight(baseURL, "/"), s.File))
	}
	sb.WriteString("#EXT-X-ENDLIST\n")
	if err := os.WriteFile(path, []byte(sb.String()), 0644); err != nil {
		t.Fatalf("写播放列表: %v", err)
	}
}

// s3CopyFile 复制文件（www 目录只放本次实验要用的段）。
func s3CopyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("读 %s: %v", src, err)
	}
	if err := os.WriteFile(dst, b, 0644); err != nil {
		t.Fatalf("写 %s: %v", dst, err)
	}
}

// s3HTTPGet 发一次 GET 并返回耗时与正文。
func s3HTTPGet(cl *http.Client, url string) (float64, []byte, error) {
	st := time.Now()
	resp, err := cl.Get(url)
	if err != nil {
		return float64(time.Since(st).Microseconds()) / 1000, nil, err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return float64(time.Since(st).Microseconds()) / 1000, body, nil
}

// TestS3Isolation 用真进程起服务，量「后台扫描跑起来时 /api/clean 的 p50/p95」。
//
// 口径（与 audit 里 M5 的更正一致，不把 Parser.Clean() 冒充成 /api/clean）：
//   - 扫描用 side-A 的入口 URL（每轮换一个文件名 → 扫描键不同 → 每轮真的扫一次）；
//   - 接口延迟用 side-B 的入口 URL（已预热，命中缓存 → 不再触发扫描），
//     这样量到的是「4 个并发单元在吃 CPU 时，热路径接口的延迟」；
//   - 另外单独记 side-A（同 URL）在扫描/重建窗口里的延迟，因为它含重建竞态，不能混进 p95；
//   - 扫描完成时刻取 cache/<sub>/scans/*.json 落盘时间（不靠反复请求同一 URL 探活，避免自己制造重建）。
func TestS3Isolation(t *testing.T) {
	label := s3EnvStr("QCB_S3_LABEL", "run")
	rounds := s1EnvInt("QCB_S3_ROUNDS", 3)
	rtt := time.Duration(s1EnvInt("QCB_S3_RTT_MS", 40)) * time.Millisecond
	bps := s1EnvInt("QCB_S3_BPS", 4<<20)
	if os.Getenv("QCB_S3_SKIP_HTTP") != "" {
		t.Skip("QCB_S3_SKIP_HTTP 已设置")
	}

	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	www := bxDir(t, "s3www")
	for _, s := range c.Segs {
		if s.File == "" {
			continue
		}
		dst := filepath.Join(www, s.File)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		s3CopyFile(t, filepath.Join(srcDir, s.File), dst)
	}
	rp := s3StartReplay(t, www, rtt, bps)

	runDir := bxDir(t, "s3run_"+label)
	dataDir := filepath.Join(runDir, "data")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(bxRoot(t), "data"))
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		s3CopyFile(t, filepath.Join(bxRoot(t), "data", e.Name()), filepath.Join(dataDir, e.Name()))
	}
	// 注入一个指向本地重放服务的站点（host 前缀 127.0.0.1），并带上片源 A 的段内模板
	tpl := s2LoadTemplate(t)
	var raw map[string]any
	if err := jsonUnmarshalFile(filepath.Join(dataDir, "rules.json"), &raw); err != nil {
		t.Fatalf("读 rules.json: %v", err)
	}
	tplJSON, _ := json.Marshal(tpl)
	var tplAny any
	_ = json.Unmarshal(tplJSON, &tplAny)
	labSite := map[string]any{
		"id": "s3lab", "name": "S3 实验", "parse_type": "both",
		"url_prefix": "127.0.0.1", "url_prefixes": []any{"127.0.0.1"},
		"cache_subdir": "S3", "index_mode": "auto", "detect_mode": "sequence",
		"stream_pick": "first", "enabled": true, "sort": 99,
		"ad_templates": []any{tplAny},
	}
	if sites, ok := raw["sites"].([]any); ok {
		raw["sites"] = append(sites, labSite)
	}
	if b, err := json.MarshalIndent(raw, "", "  "); err == nil {
		if err := os.WriteFile(filepath.Join(dataDir, "rules.json"), b, 0644); err != nil {
			t.Fatalf("写 rules.json: %v", err)
		}
	}

	// 构建并启动真进程（每次实验都重建，保证量的是当前代码）
	exe := filepath.Join(runDir, "qcb_s3.exe")
	build := exec.Command("go", "build", "-o", exe, ".")
	build.Dir = bxRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v %s", err, out)
	}
	port := s3FreePort(t)
	cmd := exec.Command(exe, "-addr", fmt.Sprintf(":%d", port), "-nobrowser")
	cmd.Dir = runDir
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	up := false
	for i := 0; i < 100; i++ {
		if resp, err := http.Get(base + "/api/me"); err == nil {
			resp.Body.Close()
			up = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !up {
		t.Fatalf("服务未起来：%s", logs.String())
	}
	cl := &http.Client{Timeout: 60 * time.Second}

	// side-B：只用来量接口延迟，先预热到「缓存命中 + 扫描早已完成」
	plB := filepath.Join(www, "pl_b.m3u8")
	s3WritePlaylist(t, plB, rp.URL, c)
	entryB := rp.URL + "/pl_b.m3u8"
	if _, body, err := s3HTTPGet(cl, base+"/api/clean?url="+entryB); err != nil {
		t.Fatalf("预热 B: %v", err)
	} else {
		t.Logf("预热 B: %s", strings.TrimSpace(string(body)))
	}
	scanDir := filepath.Join(runDir, "cache", "S3", "scans")
	s3WaitScans(t, scanDir, 1, 120*time.Second)

	// 空闲基线：没有扫描在跑时，热路径接口的延迟
	idle := &s3Lat{}
	for i := 0; i < 40; i++ {
		if ms, _, err := s3HTTPGet(cl, base+"/api/clean?url="+entryB); err == nil {
			idle.add(time.Duration(ms * 1000 * 1000))
		}
		time.Sleep(20 * time.Millisecond)
	}

	rows := []map[string]any{}
	for r := 1; r <= rounds; r++ {
		plA := filepath.Join(www, fmt.Sprintf("pl_a_r%d.m3u8", r))
		s3WritePlaylist(t, plA, rp.URL, c)
		entryA := fmt.Sprintf("%s/pl_a_r%d.m3u8", rp.URL, r)
		before := s3CountScans(t, scanDir)

		coldMs, coldBody, err := s3HTTPGet(cl, base+"/api/clean?url="+entryA)
		if err != nil {
			t.Fatalf("冷请求: %v", err)
		}
		var coldRes struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			URL  string `json:"url"`
			Time string `json:"Time"`
		}
		_ = json.Unmarshal(coldBody, &coldRes)
		scanStart := time.Now()

		// 扫描进行中：持续打 side-B（热路径）与 side-A（同 URL，含重建窗口）
		during := &s3Lat{}
		sameURL := &s3Lat{}
		scanDone := time.Duration(-1)
		for time.Since(scanStart) < 180*time.Second {
			if s3CountScans(t, scanDir) > before {
				scanDone = time.Since(scanStart)
				break
			}
			if ms, _, err := s3HTTPGet(cl, base+"/api/clean?url="+entryB); err == nil {
				during.add(time.Duration(ms * 1000 * 1000))
			}
			if ms, _, err := s3HTTPGet(cl, base+"/api/clean?url="+entryA); err == nil {
				sameURL.add(time.Duration(ms * 1000 * 1000))
			}
			time.Sleep(15 * time.Millisecond)
		}
		if scanDone < 0 {
			t.Fatalf("轮 %d：180s 内没等到扫描记录落盘", r)
		}
		// 扫描记录落盘后还有一次「删净化列表 + 重建」，等它稳定再确认精确版
		time.Sleep(400 * time.Millisecond)
		preciseMs, preciseBody, _ := s3HTTPGet(cl, base+"/api/clean?url="+entryA)
		var preciseRes struct {
			Msg string `json:"msg"`
			URL string `json:"url"`
		}
		_ = json.Unmarshal(preciseBody, &preciseRes)

		post := &s3Lat{}
		for i := 0; i < 20; i++ {
			if ms, _, err := s3HTTPGet(cl, base+"/api/clean?url="+entryB); err == nil {
				post.add(time.Duration(ms * 1000 * 1000))
			}
			time.Sleep(20 * time.Millisecond)
		}

		row := map[string]any{
			"round": r, "cold_ms": round3(coldMs), "cold_msg": coldRes.Msg, "cold_time_field": coldRes.Time,
			"scan_ms":    round3(float64(scanDone.Microseconds()) / 1000),
			"precise_ms": round3(preciseMs), "precise_msg": preciseRes.Msg,
			"precise_has_bg": strings.Contains(preciseRes.Msg, "后台"),
			"idle":           idle.summary(), "during": during.summary(), "same_url": sameURL.summary(),
			"post": post.summary(),
		}
		rows = append(rows, row)
		t.Logf("轮%d 冷=%.0fms 扫描=%.0fms 精确=%.0fms | 空闲 p50=%.1f/p95=%.1f | 扫描中(B) p50=%.1f/p95=%.1f n=%d | 同URL(A) p50=%.1f/p95=%.1f n=%d | 事后 p95=%.1f",
			r, coldMs, float64(scanDone.Microseconds())/1000, preciseMs,
			s3Pct(idle.durs, 50), s3Pct(idle.durs, 95),
			s3Pct(during.durs, 50), s3Pct(during.durs, 95), len(during.durs),
			s3Pct(sameURL.durs, 50), s3Pct(sameURL.durs, 95), len(sameURL.durs),
			s3Pct(post.durs, 95))
	}
	bxWriteJSON(t, filepath.Join(bxOut(t, "s3", label), "isolation.json"), map[string]any{
		"label": label, "rtt_ms": rtt.Milliseconds(), "bps": bps,
		"idle": idle.summary(), "rounds": rows,
	})
}

func s3FreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("取端口: %v", err)
	}
	p := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return p
}

func s3CountScans(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			n++
		}
	}
	return n
}

func s3WaitScans(t *testing.T, dir string, want int, timeout time.Duration) {
	t.Helper()
	st := time.Now()
	for time.Since(st) < timeout {
		if s3CountScans(t, dir) >= want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s 内没等到 %d 份扫描记录（dir=%s）", timeout, want, dir)
}

var _ = sync.WaitGroup{}
