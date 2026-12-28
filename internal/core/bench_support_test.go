package core

// 性能账本 / 实验基准的公共设施。
//
// 约定：
//   - 文件名以 _test.go 结尾，只存在于测试编译单元，绝不会进入线上二进制或请求路径；
//   - 一切真实网络抓取都先落盘到 benchdata/，之后的对照实验只读本地副本，
//     通过可限速的本地 HTTP 服务重放，保证「网络」和「CPU」可分离；
//   - 所有实验输出 JSON/CSV 到 docs/range-clean/bench/，报告里的数字都能从这些文件复算。

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------- 路径与配置

// bxRoot 返回仓库根目录（向上找到 go.mod）。
func bxRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 8; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		nd := filepath.Dir(dir)
		if nd == dir {
			break
		}
		dir = nd
	}
	t.Fatalf("找不到 go.mod（cwd=%s）", dir)
	return ""
}

// bxDir 返回 benchdata 下的子目录（自动创建）。
func bxDir(t *testing.T, sub ...string) string {
	t.Helper()
	p := filepath.Join(append([]string{bxRoot(t), "benchdata"}, sub...)...)
	if err := os.MkdirAll(p, 0755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	return p
}

// bxOut 返回 docs/range-clean/bench（报告与实验产物的落地目录）。
func bxOut(t *testing.T, sub ...string) string {
	t.Helper()
	p := filepath.Join(append([]string{bxRoot(t), "docs", "range-clean", "bench"}, sub...)...)
	if err := os.MkdirAll(p, 0755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	return p
}

// bxRules 是 data/rules.json 的最小只读映射（避免 core 测试导入 config 形成循环）。
type bxRules struct {
	Settings Settings `json:"settings"`
	Sites    []Site   `json:"sites"`
	AdsLib   AdsLib   `json:"ads_lib"`
}

func bxLoadRules(t *testing.T) *bxRules {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(bxRoot(t), "data", "rules.json"))
	if err != nil {
		t.Fatalf("读 rules.json: %v", err)
	}
	var r bxRules
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("解析 rules.json: %v", err)
	}
	if len(r.Sites) == 0 {
		t.Fatalf("rules.json 里没有站点规则")
	}
	return &r
}

// bxParser 构造一个隔离的 Parser：缓存目录在 benchdata 下，站点规则来自真实 rules.json。
func bxParser(t *testing.T, cacheDir string, mutate func(*bxRules)) *Parser {
	t.Helper()
	r := bxLoadRules(t)
	if mutate != nil {
		mutate(r)
	}
	return NewParser(&r.Settings, r.Sites, &r.AdsLib, cacheDir)
}

// bxWriteJSON 落盘 JSON（缩进，便于人工核对）。
func bxWriteJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("marshal %s: %v", path, err)
	}
	if err := os.WriteFile(path, b, 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// bxWriteCSV 落盘 CSV（rows[0] 为表头）。
func bxWriteCSV(t *testing.T, path string, rows [][]string) {
	t.Helper()
	var sb strings.Builder
	for _, r := range rows {
		for i, c := range r {
			if i > 0 {
				sb.WriteByte(',')
			}
			if strings.ContainsAny(c, ",\"\n") {
				sb.WriteString("\"" + strings.ReplaceAll(c, "\"", "\"\"") + "\"")
			} else {
				sb.WriteString(c)
			}
		}
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// ---------------------------------------------------------------- HTTP

var bxUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64)"

type bxFetchResult struct {
	Body     []byte
	Status   int
	Hops     int
	Elapsed  time.Duration
	Len      int64
	FinalURL string
}

// bxGet 抓取一个 URL（跟随跳转并统计跳数，用于看清 /redirect/ 的额外往返）。
func bxGet(rawurl string) (*bxFetchResult, error) {
	hops := 0
	cli := &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			hops = len(via)
			if hops > 10 {
				return fmt.Errorf("too many redirects")
			}
			return nil
		},
	}
	req, err := newReqWithTrace(rawurl, nil)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	out := &bxFetchResult{Body: body, Status: resp.StatusCode, Hops: hops, Elapsed: time.Since(start),
		Len: resp.ContentLength}
	if resp.Request != nil && resp.Request.URL != nil {
		out.FinalURL = resp.Request.URL.String()
	}
	return out, nil
}

// newReqWithTrace 构造带 httptrace 的 GET 请求。
func newReqWithTrace(rawurl string, tr *httptrace.ClientTrace) (*http.Request, error) {
	req, err := http.NewRequest("GET", rawurl, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", bxUA)
	if req.URL != nil {
		req.Header.Set("Referer", req.URL.Scheme+"://"+req.URL.Host+"/")
	}
	if tr != nil {
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), tr))
	}
	return req, nil
}

// bxReadAll 读空响应体。
func bxReadAll(resp *http.Response) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	b, _ := io.ReadAll(resp.Body)
	return b
}

// jsonUnmarshalFile 读 JSON 文件。
func jsonUnmarshalFile(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// ---------------------------------------------------------------- 统计

type bxStats struct {
	N      int     `json:"n"`
	SumMs  float64 `json:"sum_ms"`
	MeanMs float64 `json:"mean_ms"`
	P50Ms  float64 `json:"p50_ms"`
	P95Ms  float64 `json:"p95_ms"`
	MinMs  float64 `json:"min_ms"`
	MaxMs  float64 `json:"max_ms"`
}

func bxStat(durs []time.Duration) bxStats {
	if len(durs) == 0 {
		return bxStats{}
	}
	v := make([]float64, len(durs))
	sum := 0.0
	for i, d := range durs {
		v[i] = float64(d.Microseconds()) / 1000.0
		sum += v[i]
	}
	sort.Float64s(v)
	pick := func(q float64) float64 {
		i := int(math.Ceil(q*float64(len(v)))) - 1
		if i < 0 {
			i = 0
		}
		if i >= len(v) {
			i = len(v) - 1
		}
		return v[i]
	}
	return bxStats{N: len(v), SumMs: sum, MeanMs: sum / float64(len(v)),
		P50Ms: pick(0.5), P95Ms: pick(0.95), MinMs: v[0], MaxMs: v[len(v)-1]}
}

// ---------------------------------------------------------------- TS 解析（零解码）

// bxTSInfo 是「不调用 ffmpeg」从 TS 字节里能直接读出的全部信号。
// 它是「零解码闸门」和「不用逐段 ffprobe」两项实验的基础。
type bxTSInfo struct {
	Bytes        int            `json:"bytes"`
	Packets      int            `json:"packets"`
	NullRatio    float64        `json:"null_ratio"`
	PIDs         map[int]int    `json:"pid_packets"`
	PMTPID       int            `json:"pmt_pid"`
	VideoPID     int            `json:"video_pid"`
	AudioPID     int            `json:"audio_pid"`
	Format       string         `json:"format"`
	Width        int            `json:"width"`
	Height       int            `json:"height"`
	ProfileIDC   int            `json:"profile_idc"`
	LevelIDC     int            `json:"level_idc"`
	FPSFromSPS   float64        `json:"fps_from_sps"`
	SPSCount     int            `json:"sps_count"`
	FPSFromDTS   float64        `json:"fps_from_dts"`
	PESVideo     int            `json:"video_pes"`
	SliceFrames  int            `json:"slice_frames"`
	Keyframes    int            `json:"keyframes"`
	FirstDTS     int64          `json:"first_dts"`
	LastDTS      int64          `json:"last_dts"`
	DTSSpan      float64        `json:"dts_span_s"`
	FirstPTS     int64          `json:"first_pts"`
	PTSMinusDTS  int64          `json:"pts_minus_dts"`
	CCErr        int            `json:"cc_errors"`
	DTSDesc      int            `json:"dts_nonmono"`
	PCRBase      int64          `json:"pcr_base"`
	ADTSFrames   int            `json:"adts_frames"`
	ADTSProfile  int            `json:"adts_profile"`
	ADTSSampleHz int            `json:"adts_sample_hz"`
	ADTSChannels int            `json:"adts_channels"`
	PESMaxSize   int            `json:"pes_max_size"`
	KeyPESPtsGap float64        `json:"key_pes_pts_gap"`
	AudioBytes   int            `json:"audio_bytes"`
	VideoBytes   int            `json:"video_bytes"`
	AudMarkers   int            `json:"aud_markers"`
	HasPAT       bool           `json:"has_pat"`
	HasPMT       bool           `json:"has_pmt"`
	Err          string         `json:"err,omitempty"`
	Extra        map[string]any `json:"-"`
}

type bxPESBuf struct {
	pid int
	buf []byte
}

// bxParseTS 单遍扫描 TS：解析 PAT/PMT、PES 时间戳、H.264 SPS、切片首宏块、ADTS 帧头。
// 全程不解码，成本约等于内存带宽。
func bxParseTS(b []byte) *bxTSInfo {
	info := &bxTSInfo{PIDs: map[int]int{}, Bytes: len(b)}
	if len(b) < 188 || b[0] != 0x47 {
		info.Err = "不是 TS（sync 0x47 缺失）"
		return info
	}
	pmtPIDs := map[int]bool{}
	esTypes := map[int]int{}
	cc := map[int]int{}
	ccInit := map[int]bool{}
	var pes *bxPESBuf
	keyPts := []int64{}
	lastDTS := int64(-1)
	firstDTSVal := int64(0)
	firstDTSSet := false
	spsSeen := 0
	frameSeen := 0

	flush := func() {
		if pes == nil || len(pes.buf) < 9 {
			pes = nil
			return
		}
		p := pes.buf
		if p[0] != 0 || p[1] != 0 || p[2] != 1 {
			pes = nil
			return
		}
		streamID := p[3]
		isVideo := streamID >= 0xE0 && streamID <= 0xEF
		isAudio := streamID >= 0xC0 && streamID <= 0xDF
		if isVideo && info.VideoPID == 0 {
			info.VideoPID = pes.pid
		}
		if isAudio && info.AudioPID == 0 {
			info.AudioPID = pes.pid
		}
		var es []byte
		var pts, dts int64 = -1, -1
		hlen := int(p[8])
		if len(p) >= 9+hlen {
			es = p[9+hlen:]
			if hlen >= 5 && len(p) >= 14 {
				pts = bxPESTime(p[9:14])
				dts = pts
			}
			if hlen >= 10 && len(p) >= 19 {
				dts = bxPESTime(p[14:19])
			}
		}
		if isVideo {
			info.PESVideo++
			if len(p) > info.PESMaxSize {
				info.PESMaxSize = len(p)
			}
			info.VideoBytes += len(es)
			if pts >= 0 && info.FirstPTS == 0 {
				info.FirstPTS = pts
				info.FirstDTS = dts
				info.PTSMinusDTS = pts - dts
			}
			if dts >= 0 {
				if !firstDTSSet {
					firstDTSSet = true
					firstDTSVal = dts
					info.FirstDTS = dts
					info.LastDTS = dts
				} else if lastDTS >= 0 {
					if dts <= lastDTS {
						info.DTSDesc++
					} else {
						info.LastDTS = dts
					}
				}
				lastDTS = dts
			}
			for i := 0; i+4 < len(es); i++ {
				if es[i] != 0 || es[i+1] != 0 || es[i+2] != 1 {
					continue
				}
				nal := es[i+3] & 0x1F
				switch nal {
				case 7:
					spsSeen++
					if w, h, pr, lv, fps, ok := bxParseSPS(es[i+3:]); ok {
						if info.Width == 0 {
							info.Width, info.Height = w, h
							info.ProfileIDC, info.LevelIDC = pr, lv
							info.FPSFromSPS = fps
						}
					}
				case 9:
					info.AudMarkers++
				case 1, 5:
					if firstMB, ok := bxSliceFirstMB(es[i+3:]); ok && firstMB == 0 {
						frameSeen++
						if nal == 5 {
							info.Keyframes++
							if pts >= 0 {
								keyPts = append(keyPts, pts)
							}
						}
					}
				}
				i += 3
			}
		} else if isAudio {
			info.AudioBytes += len(es)
			for i := 0; i+7 < len(es); i++ {
				if es[i] != 0xFF || es[i+1]&0xF0 != 0xF0 {
					continue
				}
				flen := (int(es[i+3]&0x03) << 11) | (int(es[i+4]) << 3) | (int(es[i+5]&0xE0) >> 5)
				if flen <= 7 || i+flen > len(es) {
					continue
				}
				info.ADTSFrames++
				if info.ADTSFrames == 1 {
					info.ADTSProfile = int(es[i+2]&0xC0)>>6 + 1
					sri := int(es[i+2]&0x3C) >> 2
					rates := []int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
					if sri < len(rates) {
						info.ADTSSampleHz = rates[sri]
					}
					info.ADTSChannels = int(es[i+2]&0x01)<<2 | int(es[i+3]&0xC0)>>6
				}
				i += flen - 1
			}
		}
		pes = nil
	}

	for off := 0; off+188 <= len(b); off += 188 {
		if b[off] != 0x47 {
			j := off + 1
			for j+188 <= len(b) && b[j] != 0x47 {
				j++
			}
			if j+188 > len(b) {
				break
			}
			off = j - 188
			continue
		}
		info.Packets++
		p := b[off : off+188]
		pid := int(p[1]&0x1F)<<8 | int(p[2])
		info.PIDs[pid]++
		pusi := p[1]&0x40 != 0
		afc := (p[3] >> 4) & 0x03
		ccv := int(p[3] & 0x0F)
		if pid != 0x1FFF {
			if ccInit[pid] {
				if (cc[pid]+1)&0x0F != ccv {
					info.CCErr++
				}
			}
			ccInit[pid] = true
			cc[pid] = ccv
		}
		payoff := 4
		if afc&2 != 0 {
			alen := int(p[4])
			if afc&1 != 0 {
				payoff = 5 + alen
			} else {
				payoff = 4 + 1 + alen
			}
			if alen > 0 && len(p) > 10 {
				flags := p[5]
				if flags&0x10 != 0 {
					info.PCRBase = int64(p[6])<<25 | int64(p[7])<<17 | int64(p[8])<<9 | int64(p[9])<<1 | int64(p[10])>>7
				}
			}
		}
		if (pid == 0 || pmtPIDs[pid]) && pusi && payoff < 188 {
			sec := p[payoff:]
			if len(sec) < 4 {
				continue
			}
			ptr := int(sec[0]) // pointer_field
			if 1+ptr+3 > len(sec) {
				continue
			}
			s := sec[1+ptr:]
			tableID := s[0]
			slen := int(s[1]&0x0F)<<8 | int(s[2])
			end := 3 + slen - 4 // 去掉 CRC32
			if end > len(s) {
				end = len(s)
			}
			switch tableID {
			case 0x00: // PAT：section 头 8 字节后是 program 表
				for i := 8; i+4 <= end; i += 4 {
					prog := int(s[i])<<8 | int(s[i+1])
					ppid := int(s[i+2]&0x1F)<<8 | int(s[i+3])
					if prog != 0 {
						info.HasPAT = true
						pmtPIDs[ppid] = true
						info.PMTPID = ppid
					}
				}
			case 0x02: // PMT：section 头 12 字节后是 program_info，再后是 ES 循环
				if end <= 12 {
					continue
				}
				info.HasPMT = true
				pil := int(s[10]&0x0F)<<8 | int(s[11])
				for i := 12 + pil; i+5 <= end; {
					st := s[i]
					epid := int(s[i+1]&0x1F)<<8 | int(s[i+2])
					esl := int(s[i+3]&0x0F)<<8 | int(s[i+4])
					if st != 0 && esl >= 0 {
						esTypes[epid] = int(st)
					}
					if 5+esl <= 0 {
						break
					}
					i += 5 + esl
				}
			}
			continue
		}
		if payoff >= 188 {
			continue
		}
		payload := p[payoff:]
		if st, ok := esTypes[pid]; ok {
			switch {
			case st == 0x1B || st == 0x24 || st == 0x02:
				if info.VideoPID == 0 {
					info.VideoPID = pid
				}
			case st == 0x0F || st == 0x03 || st == 0x04 || st == 0x11:
				if info.AudioPID == 0 {
					info.AudioPID = pid
				}
			}
		}
		if pusi {
			flush()
			pes = &bxPESBuf{pid: pid}
			pes.buf = append(pes.buf, payload...)
		} else if pes != nil && pes.pid == pid {
			if len(pes.buf) < 1<<20 {
				pes.buf = append(pes.buf, payload...)
			}
		}
	}
	flush()

	info.SPSCount = spsSeen
	info.SliceFrames = frameSeen
	if info.VideoPID != 0 {
		if st, ok := esTypes[info.VideoPID]; ok {
			switch st {
			case 0x1B:
				info.Format = "h264"
			case 0x24:
				info.Format = "hevc"
			}
		}
	}
	if n := info.PIDs[0x1FFF]; n > 0 && info.Packets > 0 {
		info.NullRatio = float64(n) / float64(info.Packets)
	}
	if len(keyPts) >= 2 {
		d := float64(keyPts[len(keyPts)-1]-keyPts[0]) / 90000.0 / float64(len(keyPts)-1)
		info.KeyPESPtsGap = math.Round(d*1000) / 1000
	}
	if firstDTSSet && info.LastDTS > firstDTSVal && frameSeen > 1 {
		info.FirstDTS = firstDTSVal
		info.DTSSpan = float64(info.LastDTS-firstDTSVal) / 90000.0
		info.FPSFromDTS = math.Round(float64(frameSeen-1)/info.DTSSpan*1000) / 1000
	}
	return info
}

// bxPESTime 解 5 字节 PTS/DTS（33 位，单位 90kHz）。
func bxPESTime(b []byte) int64 {
	if len(b) < 5 {
		return -1
	}
	return int64(b[0]&0x0E)<<29 |
		int64(b[1]&0xFF)<<22 |
		int64(b[2]&0xFE)<<14 |
		int64(b[3]&0xFF)<<7 |
		int64(b[4]&0xFE)>>1
}

// bxRBSP 去掉防竞争字节（00 00 03 -> 00 00）。
func bxRBSP(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if i+2 < len(b) && b[i] == 0 && b[i+1] == 0 && b[i+2] == 3 {
			out = append(out, 0, 0)
			i += 2
			continue
		}
		out = append(out, b[i])
	}
	return out
}

type bxBitReader struct {
	b   []byte
	pos int
}

func (r *bxBitReader) bit() uint32 {
	if r.pos/8 >= len(r.b) {
		return 0
	}
	v := (r.b[r.pos/8] >> (7 - uint(r.pos%8))) & 1
	r.pos++
	return uint32(v)
}

func (r *bxBitReader) bits(n int) uint32 {
	var v uint32
	for i := 0; i < n; i++ {
		v = v<<1 | r.bit()
	}
	return v
}

func (r *bxBitReader) ue() uint32 {
	zeros := 0
	for r.bit() == 0 && zeros < 32 {
		zeros++
	}
	if zeros == 0 {
		return 0
	}
	return (1 << uint(zeros)) - 1 + r.bits(zeros)
}

// bxSliceFirstMB 读 slice 头的 first_mb_in_slice（用于数帧，不解码）。
func bxSliceFirstMB(nal []byte) (uint32, bool) {
	if len(nal) < 2 {
		return 0, false
	}
	body := bxRBSP(nal[1:])
	r := &bxBitReader{b: body}
	return r.ue(), true
}

// bxParseSPS 解析 H.264 SPS 的宽高/profile/level 与 VUI 帧率。
func bxParseSPS(nal []byte) (w, h, profile, level int, fps float64, ok bool) {
	if len(nal) < 4 {
		return 0, 0, 0, 0, 0, false
	}
	body := bxRBSP(nal[1:])
	r := &bxBitReader{b: body}
	profile = int(r.bits(8))
	r.bits(8)
	level = int(r.bits(8))
	r.ue()
	chroma := uint32(1)
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		chroma = r.ue()
		if chroma == 3 {
			r.bit()
		}
		r.ue()
		r.ue()
		r.bit()
		if r.bit() == 1 {
			n := 8
			if chroma == 3 {
				n = 12
			}
			for i := 0; i < n; i++ {
				if r.bit() == 1 {
					size := 16
					if i >= 6 {
						size = 64
					}
					last, next := int32(8), int32(8)
					for j := 0; j < size; j++ {
						if next != 0 {
							next = (last + int32(r.ue())) & 0xFF
							if next >= 128 {
								next -= 256
							}
							last = next
						}
					}
				}
			}
		}
	}
	r.ue()
	pocType := r.ue()
	if pocType == 0 {
		r.ue()
	} else if pocType == 1 {
		r.bit()
		r.ue()
		r.ue()
		n := r.ue()
		for i := uint32(0); i < n && i < 256; i++ {
			r.ue()
		}
	}
	r.ue()
	r.bit()
	wMBs := r.ue() + 1
	hMaps := r.ue() + 1
	frameMbsOnly := r.bit()
	if frameMbsOnly == 0 {
		r.bit()
	}
	r.bit()
	if r.bit() == 1 {
		r.ue()
		r.ue()
		r.ue()
		r.ue()
	}
	if r.bit() == 1 {
		if r.bit() == 1 {
			if r.bits(8) == 255 {
				r.bits(16)
				r.bits(16)
			}
		}
		if r.bit() == 1 {
			r.bit()
		}
		if r.bit() == 1 {
			r.bits(3)
			r.bit()
			if r.bit() == 1 {
				r.bits(8)
				r.bits(8)
				r.bits(8)
			}
		}
		if r.bit() == 1 {
			r.ue()
			r.ue()
		}
		if r.bit() == 1 {
			ticks := r.bits(32)
			scale := r.bits(32)
			if ticks > 0 && scale > 0 {
				fps = float64(scale) / (2.0 * float64(ticks))
			}
			r.bit()
		}
	}
	w = int(wMBs) * 16
	h = int(hMaps) * 16 * (2 - int(frameMbsOnly))
	return w, h, profile, level, math.Round(fps*1000) / 1000, true
}

// ---------------------------------------------------------------- ffmpeg 只读辅助

func bxFFmpegPath(t *testing.T) string {
	t.Helper()
	p, err := mediaExecPath("ffmpeg")
	if err != nil {
		t.Fatalf("ffmpeg 不可用: %v", err)
	}
	return p
}

func bxFFprobePath(t *testing.T) string {
	t.Helper()
	p, err := mediaExecPath("ffprobe")
	if err != nil {
		t.Fatalf("ffprobe 不可用: %v", err)
	}
	return p
}

// bxProbeCount 用 ffprobe 数帧/包（mode = frames|packets）。
func bxProbeCount(t *testing.T, path, mode string) (int, time.Duration, error) {
	t.Helper()
	entry := "nb_read_frames"
	args := []string{"-v", "error", "-select_streams", "v:0"}
	if mode == "packets" {
		entry = "nb_read_packets"
		args = append(args, "-count_packets")
	} else {
		args = append(args, "-count_frames")
	}
	args = append(args, "-show_entries", "stream="+entry, "-of", "default=nw=1:nk=1", path)
	cmd := exec.Command(bxFFprobePath(t), args...)
	start := time.Now()
	out, err := cmd.Output()
	d := time.Since(start)
	if err != nil {
		return 0, d, err
	}
	v, _ := strconv.Atoi(strings.TrimSpace(strings.Split(string(out), "\n")[0]))
	return v, d, nil
}

// bxFramesRaw 解出 32x18 灰度缩略帧（与线上 extractVideoFramesFile 完全一致）。
func bxFramesRaw(t *testing.T, path string) ([]byte, int, float64, time.Duration) {
	t.Helper()
	start := time.Now()
	frames, n, fps, err := extractVideoFramesFile(path)
	if err != nil {
		t.Fatalf("extractVideoFramesFile(%s): %v", path, err)
	}
	return frames, n, fps, time.Since(start)
}

// bxGrayFrames 解出指定尺寸的灰度帧（用于逐帧最近邻比对）。
func bxGrayFrames(t *testing.T, w, h int, args ...string) ([]byte, int, time.Duration) {
	t.Helper()
	vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray",
		w, h, w, h)
	full := append([]string{"-hide_banner", "-v", "error"}, args...)
	full = append(full, "-vf", vf, "-f", "rawvideo", "pipe:1")
	cmd := exec.Command(bxFFmpegPath(t), full...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	start := time.Now()
	out, err := cmd.Output()
	d := time.Since(start)
	if err != nil {
		t.Fatalf("ffmpeg %v: %v %s", args, err, errBuf.String())
	}
	n := w * h
	return out, len(out) / n, d
}

// ---------------------------------------------------------------- 本地重放服务

// bxReplay 是可限速的本地文件服务：用来把「网络」从「CPU」里剥出来。
type bxReplay struct {
	URL      string
	ln       net.Listener
	srv      *http.Server
	requests atomic.Int64
	bytes    atomic.Int64
}

// bxStartReplay 在 dir 上起一个静态服务；bytesPerSec<=0 表示不限速。
func bxStartReplay(t *testing.T, dir string, bytesPerSec int) *bxReplay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	r := &bxReplay{ln: ln}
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
			n, err := f.Read(buf)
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
			if err != nil {
				break
			}
		}
		r.requests.Add(1)
		r.bytes.Add(total)
	})
	srv := &http.Server{Handler: mux}
	r.srv = srv
	go func() { _ = srv.Serve(ln) }()
	r.URL = "http://" + ln.Addr().String()
	t.Cleanup(func() { _ = srv.Close() })
	return r
}

// ---------------------------------------------------------------- 语料

// bxSeg 是语料矩阵里的一段：真实 URL + 本地副本。
type bxSeg struct {
	Idx      int     `json:"idx"`
	Dur      float64 `json:"dur"`
	URL      string  `json:"url"`
	File     string  `json:"file"`
	Bytes    int     `json:"bytes"`
	FetchMs  float64 `json:"fetch_ms"`
	Hops     int     `json:"hops"`
	Disc     bool    `json:"disc"`
	DiscPair bool    `json:"disc_pair"`
	Block    int     `json:"block"`
	AdLabel  string  `json:"ad_label"`
	Note     string  `json:"note,omitempty"`
}

// bxBlocks 由 segs 计算 DISCONTINUITY 分块。
func bxBlocks(segs []bxSeg) [][2]int {
	starts := []int{}
	for i := range segs {
		if i == 0 || segs[i].Disc {
			starts = append(starts, i)
		}
	}
	out := make([][2]int, 0, len(starts))
	for k, st := range starts {
		en := len(segs) - 1
		if k+1 < len(starts) {
			en = starts[k+1] - 1
		}
		out = append(out, [2]int{st, en})
	}
	return out
}

// bxPlaylist 把本地副本写成一份可被 Parser 直接消费的 m3u8（URL 指向重放服务）。
func bxPlaylist(t *testing.T, path, baseURL string, segs []bxSeg) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:18\n#EXT-X-MEDIA-SEQUENCE:0\n")
	for i, s := range segs {
		if i > 0 && s.Disc {
			sb.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		sb.WriteString(fmt.Sprintf("#EXTINF:%.3f,\n%s/%s\n", s.Dur, strings.TrimRight(baseURL, "/"), s.File))
	}
	sb.WriteString("#EXT-X-ENDLIST\n")
	if err := os.WriteFile(path, []byte(sb.String()), 0644); err != nil {
		t.Fatalf("write playlist: %v", err)
	}
}

// bxDownload 抓取 segs 到 dir，返回带 Bytes/FetchMs 的副本。
func bxDownload(t *testing.T, dir string, segs []bxSeg, workers int) []bxSeg {
	t.Helper()
	out := make([]bxSeg, len(segs))
	copy(out, segs)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i := range out {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res, err := bxGet(out[i].URL)
			if err != nil {
				out[i].Note = "fetch_err:" + err.Error()
				return
			}
			out[i].Bytes = len(res.Body)
			out[i].FetchMs = float64(res.Elapsed.Microseconds()) / 1000
			out[i].Hops = res.Hops
			name := fmt.Sprintf("seg%04d.ts", out[i].Idx)
			if err := os.WriteFile(filepath.Join(dir, name), res.Body, 0644); err != nil {
				out[i].Note = "write_err:" + err.Error()
				return
			}
			out[i].File = name
		}(i)
	}
	wg.Wait()
	return out
}

// bxReadFile 读本地语料。
func bxReadFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return b
}

// bxConcat 拼接多段 TS（用于 pipe 输入的块级解码实验）。
func bxConcat(files ...[]byte) []byte {
	n := 0
	for _, f := range files {
		n += len(f)
	}
	out := make([]byte, 0, n)
	for _, f := range files {
		out = append(out, f...)
	}
	return out
}

// bxBufReader 把字节切片包成 io.Reader（便于喂给 ffmpeg stdin）。
func bxBufReader(b []byte) io.Reader { return bytes.NewReader(b) }

// ---------------------------------------------------------------- 帧级比对

// bxThumbDiff 返回两帧（w*h 灰度）的平均绝对差。
func bxThumbDiff(a, b []byte) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return math.MaxFloat64
	}
	s := 0
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		s += d
	}
	return float64(s) / float64(len(a))
}

// bxPR 以帧区间集合计算 precision / recall（区间为 [start,end) 帧号）。
type bxSpan struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

func bxSpanFrames(spans []bxSpan) map[int]bool {
	m := map[int]bool{}
	for _, s := range spans {
		for i := s.Start; i < s.End; i++ {
			m[i] = true
		}
	}
	return m
}

// bxPRExact 帧级 precision/recall（无容差）。
func bxPRExact(truth, pred []bxSpan) (p, r float64, tp, fp, fn int) {
	tm, pm := bxSpanFrames(truth), bxSpanFrames(pred)
	for i := range pm {
		if tm[i] {
			tp++
		} else {
			fp++
		}
	}
	for i := range tm {
		if !pm[i] {
			fn++
		}
	}
	if tp+fp > 0 {
		p = float64(tp) / float64(tp+fp)
	}
	if tp+fn > 0 {
		r = float64(tp) / float64(tp+fn)
	}
	return
}

// bxPRTol 宽容匹配：预测边界与真实边界相差 ≤ tol 帧即算命中。
func bxPRTol(truth, pred []bxSpan, tol int) (p, r float64) {
	hit := 0
	for _, t := range truth {
		for _, p := range pred {
			if absInt(p.Start-t.Start) <= tol && absInt(p.End-t.End) <= tol {
				hit++
				break
			}
		}
	}
	if len(truth) > 0 {
		r = float64(hit) / float64(len(truth))
	}
	hitP := 0
	for _, p := range pred {
		for _, t := range truth {
			if absInt(p.Start-t.Start) <= tol && absInt(p.End-t.End) <= tol {
				hitP++
				break
			}
		}
	}
	if len(pred) > 0 {
		p = float64(hitP) / float64(len(pred))
	}
	return
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// bxAudioPCM 解出 16bit 单声道 PCM（用于音频对齐与能量特征）。
func bxAudioPCM(t *testing.T, path string, rate int) ([]int16, time.Duration) {
	t.Helper()
	cmd := exec.Command(bxFFmpegPath(t), "-hide_banner", "-v", "error", "-i", path,
		"-vn", "-ac", "1", "-ar", strconv.Itoa(rate), "-f", "s16le", "pipe:1")
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	start := time.Now()
	out, err := cmd.Output()
	d := time.Since(start)
	if err != nil {
		t.Logf("audio decode %s: %v %s", path, err, errBuf.String())
		return nil, d
	}
	pcm := make([]int16, len(out)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(out[i*2:]))
	}
	return pcm, d
}

// bxAudioOffset 用互相关估两段 PCM 的偏移（秒）。
func bxAudioOffset(a, b []int16, rate int, maxLag float64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	dec := rate / 2000
	if dec < 1 {
		dec = 1
	}
	rate /= dec
	da := make([]float64, 0, len(a)/dec+1)
	for i := 0; i < len(a); i += dec {
		da = append(da, float64(a[i]))
	}
	db := make([]float64, 0, len(b)/dec+1)
	for i := 0; i < len(b); i += dec {
		db = append(db, float64(b[i]))
	}
	maxN := int(maxLag * float64(rate))
	if maxN > len(da) {
		maxN = len(da)
	}
	if maxN > len(db) {
		maxN = len(db)
	}
	bestLag, bestScore := 0, math.Inf(-1)
	for lag := -maxN; lag <= maxN; lag++ {
		s, n := 0.0, 0
		for i := 0; i < len(da); i++ {
			j := i + lag
			if j < 0 || j >= len(db) {
				continue
			}
			s += da[i] * db[j]
			n++
		}
		if n < rate/10 {
			continue
		}
		score := s / float64(n)
		if score > bestScore {
			bestScore, bestLag = score, lag
		}
	}
	return float64(bestLag) / float64(rate)
}

// bxGOMAXPROCS 在测量期间临时把 GOMAXPROCS 设为 n，并在结束时还原。
func bxGOMAXPROCS(n int) func() {
	old := runtime.GOMAXPROCS(n)
	return func() { runtime.GOMAXPROCS(old) }
}
