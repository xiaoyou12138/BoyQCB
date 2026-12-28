package core

// 实验 5：并发（并行下载 vs 并行解码）在 4/8 核下的墙钟时间。
// 实验 6：缓存键归一化（去 token/query/滚动切片）对命中率的影响，用真实入口链接集合估算。
// 实验 7：扫描命中后用已下载字节预热裁剪段，首播首次请求耗时。
// 实验 8：-hwaccel 实测收益（有核显/独显才可用）。
//
//	go test ./internal/core -run 'TestBenchExp5678' -v -timeout 2400s

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------- 实验 5

type bxWork struct {
	Seg  bxSeg
	File string
}

func TestBenchExp5678(t *testing.T) {
	exp5(t)
	exp6(t)
	exp7(t)
	exp8(t)
}

func exp5(t *testing.T) {
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	blocks := bxCandidateBlocks(t, c)
	var work []bxWork
	for _, blk := range blocks {
		for i := blk[0]; i <= blk[1]; i++ {
			work = append(work, bxWork{Seg: c.Segs[i], File: filepath.Join(srcDir, c.Segs[i].File)})
		}
	}
	rp := bxStartReplay(t, srcDir, 0)

	// 一次「抓取 + 解码」的工作单元（与线上 readRangeBlock 同构）
	one := func(w bxWork, threads int) (time.Duration, int) {
		st := time.Now()
		res, err := bxGet(rp.URL + "/" + filepath.Base(w.File))
		if err != nil {
			return 0, 0
		}
		extra := []string{}
		if threads > 0 {
			extra = []string{"-threads", fmt.Sprint(threads)}
		}
		vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray",
			templateThumbW, templateThumbH, templateThumbW, templateThumbH)
		args := []string{"-hide_banner", "-v", "error", "-i", "pipe:0", "-map", "0:v:0", "-an"}
		args = append(args, extra...)
		args = append(args, "-vf", vf)
		args = append(args, videoFPSArgs(bxFFmpegPath(t))...)
		args = append(args, "-f", "rawvideo", "pipe:1")
		cmd := exec.Command(bxFFmpegPath(t), args...)
		cmd.Stdin = bxBufReader(res.Body)
		out, _ := cmd.Output()
		return time.Since(st), len(out) / (templateThumbW * templateThumbH)
	}

	type row struct {
		Strategy string  `json:"strategy"`
		Cores    int     `json:"cores"`
		Workers  int     `json:"workers"`
		FfmpegThr int    `json:"ffmpeg_threads"`
		WallMs   float64 `json:"wall_ms"`
		Frames   int     `json:"frames"`
	}
	rows := []row{}
	for _, cores := range []int{4, 8} {
		restore := bxGOMAXPROCS(cores)
		for _, thr := range []int{0, 1} {
			for _, workers := range []int{1, 2, 4, 8} {
				st := time.Now()
				frames := 0
				var mu sync.Mutex
				sem := make(chan struct{}, workers)
				var wg sync.WaitGroup
				for _, w := range work {
					wg.Add(1)
					go func(w bxWork) {
						defer wg.Done()
						sem <- struct{}{}
						defer func() { <-sem }()
						_, n := one(w, thr)
						mu.Lock()
						frames += n
						mu.Unlock()
					}(w)
				}
				wg.Wait()
				wall := time.Since(st)
				rows = append(rows, row{Strategy: "并行抓取+解码", Cores: cores, Workers: workers,
					FfmpegThr: thr, WallMs: ms(wall), Frames: frames})
				t.Logf("cores=%d ffmpeg-threads=%d workers=%d → %.0fms（%d 帧）", cores, thr, workers, ms(wall), frames)
			}
		}
		restore()
	}
	// 纯串行基线（参考，单进程默认线程）
	{
		st := time.Now()
		frames := 0
		for _, w := range work {
			_, n := one(w, 0)
			frames += n
		}
		rows = append(rows, row{Strategy: "全串行", Cores: 0, Workers: 1, FfmpegThr: 0,
			WallMs: ms(time.Since(st)), Frames: frames})
		t.Logf("全串行：%.0fms（%d 帧）", ms(time.Since(st)), frames)
	}
	bxWriteJSON(t, filepath.Join(bxOut(t, "exp5"), "concurrency.json"), rows)
}

// ---------------------------------------------------------------- 实验 6

// bxCollectLinks 收集仓库里真实出现过的 m3u8 入口链接。
func bxCollectLinks(t *testing.T) []string {
	t.Helper()
	out := []string{}
	var disc struct {
		Sources map[string]struct {
			Hosts map[string]struct {
				Sample string `json:"sample"`
			} `json:"hosts"`
		} `json:"sources"`
	}
	if b, err := os.ReadFile(filepath.Join(bxRoot(t), "data", "discovered.json")); err == nil {
		_ = json.Unmarshal(b, &disc)
	}
	for _, s := range disc.Sources {
		for _, h := range s.Hosts {
			if h.Sample != "" {
				out = append(out, h.Sample)
			}
		}
	}
	var marks struct {
		Records map[string]struct {
			URL    string `json:"url"`
			SubURL string `json:"sub_url"`
		} `json:"records"`
	}
	if b, err := os.ReadFile(filepath.Join(bxRoot(t), "data", "marks.json")); err == nil {
		_ = json.Unmarshal(b, &marks)
	}
	for _, m := range marks.Records {
		if m.URL != "" {
			out = append(out, m.URL)
		}
		if m.SubURL != "" {
			out = append(out, m.SubURL)
		}
	}
	return out
}

// bxNormKey 归一化：去掉 query/token、去掉协议差异、折叠镜像主机名编号。
func bxNormKey(raw string, foldMirror bool) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	host := strings.ToLower(u.Hostname())
	if foldMirror {
		// xgplay17 → xgplay#；v15.wsyzym3u8.com → wsyzym3u8.com 家族
		host = foldHost(host)
	}
	path := u.Path
	// 滚动切片：index.m3u8 / index_1.m3u8 视为同一入口
	path = rollingTailRe.ReplaceAllString(path, ".m3u8")
	return host + path
}

func foldHost(h string) string {
	// 去掉前导版本号子域 v1./v15./svip./cdn. 等
	parts := strings.Split(h, ".")
	if len(parts) > 2 {
		first := parts[0]
		if len(first) > 1 && (first[0] == 'v' || first[0] == 'c' || first == "svip" || first == "vip" || first == "www" || first == "cdn" || first == "player") {
			// 保留主体：v15.wsyzym3u8.com → wsyzym3u8.com
			if !strings.ContainsAny(first, "0123456789") || len(parts) >= 3 {
				parts = parts[1:]
			}
		}
	}
	base := strings.Join(parts, ".")
	// xgplay17 → xgplay、lzcdn28 → lzcdn、ryiplay18 → ryiplay
	base = trailingDigitsRe.ReplaceAllString(base, "")
	return base
}

func exp6(t *testing.T) {
	links := bxCollectLinks(t)
	if len(links) == 0 {
		t.Skip("没有可用于估算的真实链接")
	}
	type agg struct {
		Raw          int     `json:"raw_distinct"`
		NoQuery      int     `json:"no_query_distinct"`
		NoQueryFold  int     `json:"no_query_fold_distinct"`
		WithQuery    int     `json:"with_query_links"`
		Total        int     `json:"total_links"`
		HitRaw       float64 `json:"hit_rate_raw"`
		HitNorm      float64 `json:"hit_rate_normalized"`
		HitFold      float64 `json:"hit_rate_folded"`
		Note         string  `json:"note"`
	}
	a := agg{Total: len(links)}
	rawSet, nqSet, foldSet := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, l := range links {
		rawSet[l] = true
		nqSet[bxNormKey(l, false)] = true
		foldSet[bxNormKey(l, true)] = true
		if u, err := url.Parse(l); err == nil && u.RawQuery != "" {
			a.WithQuery++
		}
	}
	a.Raw = len(rawSet)
	a.NoQuery = len(nqSet)
	a.NoQueryFold = len(foldSet)
	// 命中率 = 1 - 冷启动次数/请求次数（假设每条链接被请求 2 次：首解析 + 二次刷新）
	reqs := 2 * len(links)
	a.HitRaw = round3(1 - float64(len(rawSet))/float64(reqs))
	a.HitNorm = round3(1 - float64(len(nqSet))/float64(reqs))
	a.HitFold = round3(1 - float64(len(foldSet))/float64(reqs))
	a.Note = "请求数按每条链接 2 次估算；去 query 只对带 token 的入口有效，折叠镜像会跨站共享缓存（风险）"
	t.Logf("真实入口链接 %d 条：带 query %d 条 → 去 query 后去重 %d，再折叠镜像 %d",
		a.Total, a.WithQuery, a.NoQuery, a.NoQueryFold)
	t.Logf("估算命中率（每条 2 次请求）：原始键 %.3f / 去 query %.3f / 去 query+折叠镜像 %.3f",
		a.HitRaw, a.HitNorm, a.HitFold)

	// 同一部片多入口（镜像域名）在真实数据里的出现频次
	filmPath := map[string]map[string]bool{}
	for _, l := range links {
		u, err := url.Parse(l)
		if err != nil {
			continue
		}
		key := u.Path
		if filmPath[key] == nil {
			filmPath[key] = map[string]bool{}
		}
		filmPath[key][u.Hostname()] = true
	}
	multi := 0
	for _, hosts := range filmPath {
		if len(hosts) > 1 {
			multi++
		}
	}
	t.Logf("同一路径出现在多个镜像域名下的情况：%d 个路径", multi)
	bxWriteJSON(t, filepath.Join(bxOut(t, "exp6"), "cachekey.json"), map[string]any{"agg": a, "multi_host_paths": multi})
}

// ---------------------------------------------------------------- 实验 7

func exp7(t *testing.T) {
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	outDir := bxOut(t, "exp7")
	rp := bxStartReplay(t, srcDir, 0)
	// 用真实广告段构造一个「段内裁剪」（保留前 300 帧 = 12s）
	adIdx := 150
	si := bxSegIndexByID(c, adIdx)
	if si < 0 {
		t.Skip("语料缺少广告段")
	}
	fps := 25.0
	trim := SegmentTrim{Index: adIdx, SourceURL: rp.URL + "/" + c.Segs[si].File, StartFrame: 0,
		EndFrame: 300, TotalFrame: int(c.Segs[si].Dur * fps), FPS: fps, Duration: 12.0}
	cacheDir := bxDir(t, "cache_trim")
	p := bxParser(t, cacheDir, nil)

	type stage struct {
		Name string  `json:"name"`
		Ms   float64 `json:"ms"`
		Note string  `json:"note"`
	}
	stages := []stage{}
	// L0：冷请求（抓取 + probe + 编码 + -count_frames 校验）
	tracePath := filepath.Join(outDir, "trace_trim_cold.jsonl")
	_ = os.Remove(tracePath)
	if err := TraceInit(tracePath); err != nil {
		t.Fatalf("trace: %v", err)
	}
	TraceSetTrace("trim-cold")
	st := time.Now()
	path, err := p.MaterializeSegmentTrim(trim, "XG")
	coldMs := ms(time.Since(st))
	TraceClose()
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	recs := bxLoadTrace(t, tracePath)
	agg := bxAggregate(recs)
	for _, k := range []string{"trim.fetch", "trim.probe", "trim.encode", "trim.count_frames"} {
		s := agg[k]
		stages = append(stages, stage{Name: k, Ms: round3(s.SumMs)})
		t.Logf("%-18s %.0fms", k, s.SumMs)
	}
	t.Logf("L0 首播冷请求总耗时 %.0fms（产物 %s）", coldMs, filepath.Base(path))

	// L1：字节已在手（扫描时已下载）→ 只做 probe+encode+count
	inPath := filepath.Join(srcDir, c.Segs[si].File)
	st1 := time.Now()
	outFile := filepath.Join(outDir, "prewarm_encode.ts")
	encMs := bxEncodeTrim(t, inPath, outFile, 0, 300, true)
	cf, cfMs, _ := bxProbeCount(t, outFile, "frames")
	l1 := ms(time.Since(st1))
	t.Logf("L1 字节预热（probe+encode+count，编码 %.0fms，校验 %.0fms，帧数 %d）总 %.0fms",
		ms(encMs), ms(cfMs), cf, l1)

	// L2：扫描时就顺手把裁剪段产好 → 首播只剩 stat+open
	st2 := time.Now()
	fi, _ := os.Stat(outFile)
	_ = fi
	l2 := ms(time.Since(st2))
	t.Logf("L2 已物化（stat）%.3fms，大小 %d", l2, fi.Size())

	// 对照：真实网络的冷请求（同一段，源站）
	pReal := bxParser(t, cacheDir, nil)
	trimReal := trim
	trimReal.SourceURL = c.Segs[si].URL
	// 先删掉可能残留的产物，保证真的是「冷」请求
	_ = os.Remove(TrimCachePath(cacheDir, "XG", trimReal))
	traceReal := filepath.Join(outDir, "trace_trim_real.jsonl")
	_ = os.Remove(traceReal)
	_ = TraceInit(traceReal)
	TraceSetTrace("trim-real")
	st3 := time.Now()
	_, err3 := pReal.MaterializeSegmentTrim(trimReal, "XG")
	realMs := ms(time.Since(st3))
	TraceClose()
	t.Logf("真实网络同段冷请求 %.0fms（err=%v）", realMs, err3)

	bxWriteJSON(t, filepath.Join(outDir, "prewarm.json"), map[string]any{
		"stages": stages, "L0_cold_local_ms": coldMs, "L1_bytes_prewarmed_ms": l1,
		"L2_materialized_ms": l2, "real_network_cold_ms": realMs, "frames_checked": cf,
	})
}

// ---------------------------------------------------------------- 实验 8

func exp8(t *testing.T) {
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	outDir := bxOut(t, "exp8")
	si := bxSegIndexByID(c, 150)
	if si < 0 {
		t.Skip("语料缺少段 150")
	}
	in := filepath.Join(srcDir, c.Segs[si].File)

	type res struct {
		Name    string  `json:"name"`
		Ms      float64 `json:"ms"`
		Frames  int     `json:"frames"`
		Bytes   int     `json:"bytes"`
		OK      bool    `json:"ok"`
		Output  string  `json:"out"`
	}
	rows := []res{}

	// 解码：软件 vs d3d11va vs cuvid
	dec := func(name string, inArgs []string) {
		vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray",
			templateThumbW, templateThumbH, templateThumbW, templateThumbH)
		args := []string{"-hide_banner", "-v", "error"}
		args = append(args, inArgs...)
		args = append(args, "-i", in, "-map", "0:v:0", "-an", "-vf", vf)
		args = append(args, videoFPSArgs(bxFFmpegPath(t))...)
		args = append(args, "-f", "rawvideo", "pipe:1")
		cmd := exec.Command(bxFFmpegPath(t), args...)
		var eb strings.Builder
		cmd.Stderr = &eb
		st := time.Now()
		out, err := cmd.Output()
		d := time.Since(st)
		r := res{Name: name, Ms: ms(d), Frames: len(out) / (templateThumbW * templateThumbH), Bytes: len(out), OK: err == nil}
		if err != nil {
			r.Output = strings.TrimSpace(eb.String())
			if len(r.Output) > 200 {
				r.Output = r.Output[:200]
			}
		}
		rows = append(rows, r)
		t.Logf("%-28s %.0fms 帧=%d 成功=%v %s", name, r.Ms, r.Frames, r.OK, r.Output)
	}
	dec("软件解码", nil)
	dec("软件解码(-threads 1)", []string{"-threads", "1"})
	dec("-hwaccel d3d11va", []string{"-hwaccel", "d3d11va"})
	dec("-hwaccel dxva2", []string{"-hwaccel", "dxva2"})
	dec("-hwaccel cuda", []string{"-hwaccel", "cuda"})
	dec("-c:v h264_cuvid", []string{"-c:v", "h264_cuvid"})

	// 编码：libx264 veryfast vs h264_nvenc（裁剪段）
	enc := func(name string, codec []string, ext string) {
		out := filepath.Join(outDir, "enc_"+ext+".ts")
		args := []string{"-hide_banner", "-y", "-v", "error", "-i", in, "-map", "0:v:0", "-map", "0:a:0",
			"-vf", "trim=start_frame=0:end_frame=300,setpts=PTS-STARTPTS",
			"-af", "asetpts=PTS-STARTPTS"}
		args = append(args, codec...)
		args = append(args, "-muxdelay", "0", "-muxpreload", "0", "-f", "mpegts", out)
		cmd := exec.Command(bxFFmpegPath(t), args...)
		var eb strings.Builder
		cmd.Stderr = &eb
		st := time.Now()
		err := cmd.Run()
		d := time.Since(st)
		frames, _, _ := bxProbeCount(t, out, "frames")
		stt, _ := os.Stat(out)
		size := int64(0)
		if stt != nil {
			size = stt.Size()
		}
		t.Logf("%-24s %.0fms 帧=%d 大小=%dB 成功=%v %s", name, ms(d), frames, size, err == nil,
			strings.TrimSpace(strings.Split(eb.String(), "\n")[0]))
		bxWriteJSON(t, filepath.Join(outDir, "enc_"+ext+".json"), map[string]any{"ms": ms(d), "frames": frames,
			"bytes": size, "ok": err == nil, "stderr": eb.String()})
	}
	enc("libx264 veryfast crf18", []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "160k"}, "x264")
	enc("h264_nvenc p4 cq19", []string{"-c:v", "h264_nvenc", "-preset", "p4", "-cq", "19",
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "160k"}, "nvenc_p4")
	// 旧版 nvenc API（2018 构建）不支持 p1..p7，退回旧 preset 名再试
	enc("h264_nvenc llhq cq19", []string{"-c:v", "h264_nvenc", "-preset", "llhq", "-cq", "19",
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "160k"}, "nvenc_llhq")
	enc("h264_nvenc hq cq19", []string{"-c:v", "h264_nvenc", "-preset", "hq", "-cq", "19",
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "160k"}, "nvenc_hq")
	// 复跑一次，检查同命令输出是否字节一致（决定缓存键是否必须随编码器换版本）
	enc("h264_nvenc llhq 复跑", []string{"-c:v", "h264_nvenc", "-preset", "llhq", "-cq", "19",
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "160k"}, "nvenc_llhq2")
	m1 := fileMD5(filepath.Join(outDir, "enc_nvenc_llhq.ts"))
	m2 := fileMD5(filepath.Join(outDir, "enc_nvenc_llhq2.ts"))
	t.Logf("NVENC 复跑字节一致 = %v（%s / %s）", m1 != "" && m1 == m2, m1, m2)
	t.Logf("x264 产物 md5=%s", fileMD5(filepath.Join(outDir, "enc_x264.ts")))
	bxWriteJSON(t, filepath.Join(outDir, "hwaccel.json"), rows)
	_ = math.Abs
}

// 正则：滚动切片尾巴与镜像编号
var (
	rollingTailRe    = regexp.MustCompile(`_\d+\.m3u8$`)
	trailingDigitsRe = regexp.MustCompile(`\d+$`)
)

// fileMD5 返回文件 md5（十六进制），失败返回空串。
func fileMD5(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}
