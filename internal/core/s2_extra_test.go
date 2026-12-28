package core

// S2 补充实验：
//   TestS2SetsarNeutral   —— setsar=1 对「逐段（学习路径）」的缩略图像素是否中性（回答既有模板要不要重标定）
//   TestS2HEVC            —— HEVC 段的零解码数帧/帧率兜底 + 拼接解码可用性
//   TestS2ColdAttribution —— 归因「冷请求 wall 比各请求耗时之和多约 0.63s」：网络分段 + 进程 CPU
//
//	go test ./internal/core -run 'TestS2SetsarNeutral|TestS2HEVC' -v -timeout 900s
//	QCB_S2_COLD=1 go test ./internal/core -run TestS2ColdAttribution -v   # 真实网络

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestS2SetsarNeutral(t *testing.T) {
	c := bxLoadCorpus(t, "A")
	outDir := bxOut(t, "s2")
	rows := []map[string]any{}
	totalDiff := 0
	checked := 0
	for _, idx := range s2WorksetSegs(c) {
		path := s2FileFor(t, c, idx)
		if path == "" {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		base, baseCnt, _, err := extractVideoFrames(raw)
		if err != nil {
			t.Fatalf("基线解码: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), decodeTimeout(1))
		withSar, err := s2DecodePipeWithFilter(ctx, [][]byte{raw}, thumbVideoFilter())
		cancel()
		if err != nil {
			t.Fatalf("setsar 解码: %v", err)
		}
		d := s2MaxDiff(base, withSar)
		if d != 0 {
			totalDiff++
		}
		rows = append(rows, map[string]any{
			"seg": idx, "frames": baseCnt, "setsar_frames": len(withSar) / (templateThumbW * templateThumbH),
			"byte_identical": d == 0, "max_abs_diff": d,
		})
		checked++
		t.Logf("段 %d: 逐段基线 %d 帧；逐段+setsar %d 帧；逐字节相同=%v 最大像素差=%d",
			idx, baseCnt, len(withSar)/(templateThumbW*templateThumbH), d == 0, d)
	}
	bxWriteJSON(t, filepath.Join(outDir, "setsar_neutral.json"), rows)
	if totalDiff > 0 {
		t.Errorf("%d/%d 段在加 setsar=1 后缩略图像素发生变化 → 既有模板需要重标定", totalDiff, checked)
	}
}

func TestS2HEVC(t *testing.T) {
	src := filepath.Join(bxDir(t, "srcA"), "seg0150.ts")
	if _, err := os.Stat(src); err != nil {
		t.Skip("缺 srcA/seg0150.ts")
	}
	outDir := bxOut(t, "s2")
	hevcPath := filepath.Join(bxDir(t, "s2"), "hevc_sample.ts")
	if _, err := os.Stat(hevcPath); err != nil {
		ff, err := mediaExecPath("ffmpeg")
		if err != nil {
			t.Fatalf("ffmpeg: %v", err)
		}
		args := []string{"-hide_banner", "-v", "error", "-y", "-i", src, "-t", "3", "-an",
			"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=none",
			"-f", "mpegts", hevcPath}
		cmd := exec.Command(ff, args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("生成 HEVC 样本失败: %v %s", err, string(out))
		}
	}
	raw, err := os.ReadFile(hevcPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	pr := probeTSStream(raw)
	ffFrames, err := probeFrameCount(hevcPath)
	if err != nil {
		t.Fatalf("ffprobe count: %v", err)
	}
	ffFPS, err := probeFPSFile(hevcPath)
	if err != nil {
		t.Fatalf("ffprobe fps: %v", err)
	}
	t.Logf("HEVC 样本 %dB codec=%s frames go/ffprobe=%d/%d fps sps=%.3f dts=%.3f ffprobe=%.3f",
		len(raw), pr.Codec, pr.Frames, ffFrames, pr.FPSFromSPS, pr.FPSFromDTS, ffFPS)

	ctx, cancel := context.WithTimeout(context.Background(), decodeTimeout(2))
	joined, err := decodeThumbFramesPipe(ctx, [][]byte{raw, raw})
	cancel()
	if err != nil {
		t.Fatalf("HEVC 拼接解码失败: %v", err)
	}
	n := templateThumbW * templateThumbH
	got := len(joined) / n
	base, baseCnt, _, err := extractVideoFrames(raw)
	if err != nil {
		t.Fatalf("HEVC 基线解码失败: %v", err)
	}
	d := s2MaxDiff(base, joined[:len(base)])
	t.Logf("HEVC 拼接：单段基线 %d 帧，两段拼接 %d 帧；首段与基线逐字节相同=%v（差 %d）",
		baseCnt, got, d == 0, d)

	bxWriteJSON(t, filepath.Join(outDir, "hevc.json"), map[string]any{
		"bytes": len(raw), "codec": pr.Codec, "go_frames": pr.Frames, "ffprobe_frames": ffFrames,
		"go_fps_sps": pr.FPSFromSPS, "go_fps_dts": pr.FPSFromDTS, "ffprobe_fps": ffFPS,
		"pipe_frames_two_segments": got, "baseline_frames_one_segment": baseCnt,
		"first_segment_byte_identical": d == 0, "max_abs_diff": d,
	})
	if pr.Codec != "hevc" {
		t.Errorf("HEVC 样本被判成 %q", pr.Codec)
	}
	if pr.Frames != ffFrames {
		t.Errorf("HEVC 零解码帧数 %d != ffprobe %d", pr.Frames, ffFrames)
	}
	if pr.FPSFromSPS != 0 {
		t.Errorf("HEVC 不应走 SPS VUI 解析，却给出 %.3f", pr.FPSFromSPS)
	}
	if pr.FPSFromDTS <= 0 {
		t.Errorf("HEVC DTS 帧率兜底未生效")
	}
	if got != 2*baseCnt {
		t.Errorf("HEVC 拼接帧数 %d != 2×%d", got, baseCnt)
	}
	if d != 0 {
		t.Errorf("HEVC 首段与逐段基线不一致（差 %d）", d)
	}
}

// ---------------------------------------------------------------- 冷请求归因

type s2Phases struct {
	mu                                   sync.Mutex
	dnsA, dnsB, connA, connB, tlsA, tlsB time.Time
	firstByte                            time.Time
}

// s2TraceRT 在真实网络上记录每个请求的分段耗时（DNS/TCP/TLS/TTFB/body）。
type s2TraceRT struct {
	base  http.RoundTripper
	ph    *s2Phases
	calls []map[string]float64
	mu    *sync.Mutex
}

func (t *s2TraceRT) RoundTrip(r *http.Request) (*http.Response, error) {
	ph := t.ph
	reqAt := time.Now()
	trace := &httptrace.ClientTrace{
		DNSStart:             func(httptrace.DNSStartInfo) { ph.mu.Lock(); ph.dnsA = time.Now(); ph.mu.Unlock() },
		DNSDone:              func(httptrace.DNSDoneInfo) { ph.mu.Lock(); ph.dnsB = time.Now(); ph.mu.Unlock() },
		ConnectStart:         func(string, string) { ph.mu.Lock(); ph.connA = time.Now(); ph.mu.Unlock() },
		ConnectDone:          func(string, string, error) { ph.mu.Lock(); ph.connB = time.Now(); ph.mu.Unlock() },
		TLSHandshakeStart:    func() { ph.mu.Lock(); ph.tlsA = time.Now(); ph.mu.Unlock() },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { ph.mu.Lock(); ph.tlsB = time.Now(); ph.mu.Unlock() },
		GotFirstResponseByte: func() { ph.mu.Lock(); ph.firstByte = time.Now(); ph.mu.Unlock() },
	}
	req := r.WithContext(httptrace.WithClientTrace(r.Context(), trace))
	resp, err := t.base.RoundTrip(req)
	headers := time.Now()
	if err != nil {
		return nil, err
	}
	body := &s2Body{rc: resp.Body, onClose: func() {
		end := time.Now()
		row := map[string]float64{
			"ms":         ms2(end.Sub(reqAt)),
			"dns_ms":     ms2(ph.dnsB.Sub(ph.dnsA)),
			"conn_ms":    ms2(ph.connB.Sub(ph.connA)),
			"tls_ms":     ms2(ph.tlsB.Sub(ph.tlsA)),
			"ttfb_ms":    ms2(ph.firstByte.Sub(reqAt)),
			"headers_ms": ms2(headers.Sub(reqAt)),
			"body_ms":    ms2(end.Sub(headers)),
		}
		t.mu.Lock()
		t.calls = append(t.calls, row)
		t.mu.Unlock()
	}}
	resp.Body = body
	return resp, nil
}

type s2Body struct {
	rc      io.ReadCloser
	onClose func()
	once    sync.Once
}

func (b *s2Body) Read(p []byte) (int, error) { return b.rc.Read(p) }
func (b *s2Body) Close() error {
	b.once.Do(b.onClose)
	return b.rc.Close()
}

func ms2(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

var s2GetProcessTimes = syscall.NewLazyDLL("kernel32.dll").NewProc("GetProcessTimes")

// s2ProcessCPU 取本进程累计 CPU 时间（秒，user、sys）。
func s2ProcessCPU() (user, sys float64) {
	var creation, exit, kernel, usr syscall.Filetime
	h, herr := syscall.GetCurrentProcess()
	if herr != nil {
		return 0, 0
	}
	r, _, _ := s2GetProcessTimes.Call(uintptr(h), uintptr(unsafe.Pointer(&creation)),
		uintptr(unsafe.Pointer(&exit)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&usr)))
	if r == 0 {
		return 0, 0
	}
	toS := func(ft syscall.Filetime) float64 {
		return float64(uint64(ft.HighDateTime)<<32|uint64(ft.LowDateTime)) / 1e7
	}
	return toS(usr), toS(kernel)
}

// TestS2ColdAttribution 归因 S1 的「冷请求 wall 比各请求耗时之和多约 0.63s」：
// 每个请求拆 DNS/TCP/TLS/TTFB/body，另外直接取进程 CPU（user+sys）增量。
// 两种连接状态都测：fresh=每轮新 client（DNS/TCP/TLS 全付）；warm=同一个 client 连续冷请求
// （连接复用，等同 S1 实验台的测法——S1 里那个 0.63s 就要在这种状态下解释）。
func TestS2ColdAttribution(t *testing.T) {
	if os.Getenv("QCB_S2_COLD") == "" {
		t.Skip("设置 QCB_S2_COLD=1 才跑真实网络采样")
	}
	outDir := bxOut(t, "s2")
	rows := []map[string]any{}
	measure := func(label string, p *Parser, round int) {
		_ = os.RemoveAll(p.Cache.Dir)
		_ = os.MkdirAll(p.Cache.Dir, 0755)
		ph := &s2Phases{}
		rt := &s2TraceRT{base: p.Client.Transport, ph: ph, mu: &sync.Mutex{}}
		p.Client = &http.Client{Timeout: p.Client.Timeout, Transport: rt}
		cpuU0, cpuS0 := s2ProcessCPU()
		st := time.Now()
		res, det := p.Clean(bxFilmA, "http://local/clean")
		wall := ms2(time.Since(st))
		cpuU1, cpuS1 := s2ProcessCPU()
		netMs := 0.0
		for _, c := range rt.calls {
			netMs += c["ms"]
		}
		row := map[string]any{
			"scenario": label, "round": round, "code": res.Code, "msg": res.Msg, "wall_ms": wall,
			"cpu_user_s": cpuU1 - cpuU0, "cpu_sys_s": cpuS1 - cpuS0,
			"cpu_total_s": (cpuU1 - cpuU0) + (cpuS1 - cpuS0),
			"net_sum_ms":  netMs, "residual_ms": wall - netMs,
			"calls": rt.calls,
		}
		if det != nil {
			row["segs"] = det.TotalSegs
			row["ads"] = det.AdsSegs
		}
		rows = append(rows, row)
		t.Logf("[%s] r%d wall=%.1fms CPU(user+sys)=%.3fs 网络 %.1fms 残差=%.1fms msg=%s",
			label, round, wall, (cpuU1-cpuU0)+(cpuS1-cpuS0), netMs, wall-netMs, res.Msg)
		for i, c := range rt.calls {
			t.Logf("    请求%d %.1fms: dns=%.1f conn=%.1f tls=%.1f ttfb=%.1f body=%.1f",
				i+1, c["ms"], c["dns_ms"], c["conn_ms"], c["tls_ms"], c["ttfb_ms"], c["body_ms"])
		}
	}

	// A) fresh：每轮新 parser/client
	for round := 1; round <= 3; round++ {
		p := bxParser(t, filepath.Join(bxRoot(t), "benchdata", "s2cache_attrib_fresh"), nil)
		if p.FindSite(bxFilmA) == nil {
			t.Fatal("片源 A 未命中站点")
		}
		measure("fresh", p, round)
		time.Sleep(1200 * time.Millisecond)
	}

	// B) warm：同一个 parser，先热身一次，再连续冷请求（连接与 TLS 已复用）
	p := bxParser(t, filepath.Join(bxRoot(t), "benchdata", "s2cache_attrib_warm"), nil)
	if p.FindSite(bxFilmA) == nil {
		t.Fatal("片源 A 未命中站点")
	}
	_ = os.RemoveAll(p.Cache.Dir)
	_ = os.MkdirAll(p.Cache.Dir, 0755)
	_, _ = p.Clean(bxFilmA, "http://local/clean") // 热身：建立连接
	for round := 1; round <= 3; round++ {
		measure("warm", p, round)
	}

	bxWriteJSON(t, filepath.Join(outDir, "cold_attribution.json"), rows)
}
