package core

// cue_trim.go：插播位定界用到的低层工具（免解码探针 + 32×18 灰度解码）。
//
// 这里只保留与「判定规则」无关的通用能力：
//   - probeCueTS：数逐帧 PES 负载，得到帧率/时长（不解码，用于算帧号与秒的换算）；
//   - decodeGray：把一段 TS 解码成 32×18 灰度帧（定界比对用）；
//   - grayMeanAbsDiff：两帧灰度图的平均绝对差（MAD），匹配阈值判据。
//
// 早先的「码率带猜边界」与「自造参考帧」判定已删除：它会把广告参考取自同一段里的正片，
// 从而把正片判成广告（实测 52234 的 150 段被裁掉 7.1s 正片）。新规则见 cue_selfsup.go。

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
)

const (
	cueTrimW, cueTrimH = 32, 18
	cueBandStep        = 0.5 // 码率带粒度（秒）；probeCueTS 保留码率带供审计
)

// cueFrame 视频一帧：相对段首时间 + PES 负载字节。
type cueFrame struct {
	T float64
	B int
}

// cueTS 一段 TS 的免解码画像。
type cueTS struct {
	Frames []cueFrame
	FPS    float64
	Total  int
	Dur    float64
	Bytes  int
	Bands  []float64
}

// probeCueTS 用「PAT/PMT + 逐帧 PES 负载」得到帧率与时长，不解码。
func probeCueTS(data []byte) *cueTS {
	out := &cueTS{Bytes: len(data)}
	if pr := probeTSStream(data); pr != nil && pr.Err == "" {
		out.FPS = pr.FPS()
		out.Total = pr.Frames
	}

	pmtPID, vpid := -1, -1
	pos := 0
	for pos < len(data) && data[pos] != 0x47 {
		pos++
	}
	for pos+188 <= len(data) && vpid < 0 {
		pkt := data[pos : pos+188]
		if pkt[0] != 0x47 {
			pos++
			continue
		}
		pid := int(pkt[1]&0x1f)<<8 | int(pkt[2])
		pusi := pkt[1]&0x40 != 0
		afc := pkt[3] >> 4 & 0x3
		off := 4
		if afc&2 != 0 {
			off = 5 + int(pkt[4])
		}
		var payload []byte
		if afc&1 != 0 && off < 188 {
			payload = pkt[off:]
		}
		if pid == 0 && pusi && len(payload) > 8 {
			sec := payload[1+int(payload[0]):]
			if len(sec) >= 8 {
				slen := int(sec[1]&0x0f)<<8 | int(sec[2])
				body := sec[8 : 3+slen-4]
				for k := 0; k+3 < len(body); k += 4 {
					if int(body[k])<<8|int(body[k+1]) != 0 {
						pmtPID = int(body[k+2]&0x1f)<<8 | int(body[k+3])
					}
				}
			}
		} else if pid == pmtPID && pusi && len(payload) > 12 {
			sec := payload[1+int(payload[0]):]
			if len(sec) >= 12 {
				slen := int(sec[1]&0x0f)<<8 | int(sec[2])
				i := 12 + (int(sec[10]&0x0f)<<8 | int(sec[11]))
				end := 3 + slen - 4
				for i+5 <= end {
					epid := int(sec[i+1]&0x1f)<<8 | int(sec[i+2])
					if sec[i] != 0x0f && sec[i] != 0x03 {
						vpid = epid
					}
					i += 5 + (int(sec[i+3]&0x0f)<<8 | int(sec[i+4]))
				}
			}
		}
		pos += 188
	}
	if vpid < 0 {
		return out
	}

	var t0 int64 = -1
	curT := 0.0
	acc := 0
	flush := func() {
		if acc > 0 {
			out.Frames = append(out.Frames, cueFrame{T: curT, B: acc})
		}
		acc = 0
	}
	pos = 0
	for pos+188 <= len(data) {
		pkt := data[pos : pos+188]
		if pkt[0] != 0x47 {
			pos++
			continue
		}
		pid := int(pkt[1]&0x1f)<<8 | int(pkt[2])
		if pid != vpid {
			pos += 188
			continue
		}
		pusi := pkt[1]&0x40 != 0
		afc := pkt[3] >> 4 & 0x3
		off := 4
		if afc&2 != 0 {
			off = 5 + int(pkt[4])
		}
		var payload []byte
		if afc&1 != 0 && off < 188 {
			payload = pkt[off:]
		}
		if pusi {
			flush()
			if len(payload) > 14 && payload[0] == 0 && payload[1] == 0 && payload[2] == 1 && payload[7]&0x80 != 0 {
				b := payload[9:14]
				pts := int64((b[0]>>1)&0x07)<<30 | int64(b[1])<<22 | int64((b[2]>>1)&0x7f)<<15 |
					int64(b[3])<<7 | int64((b[4]>>1)&0x7f)
				if t0 < 0 {
					t0 = pts
				}
				curT = float64(pts-t0) / 90000.0
			}
		}
		acc += len(payload)
		pos += 188
	}
	flush()
	if len(out.Frames) > 0 {
		out.Dur = out.Frames[len(out.Frames)-1].T
	}
	if out.Total == 0 {
		out.Total = len(out.Frames)
	}
	if out.FPS <= 0 && out.Dur > 0.5 {
		out.FPS = math.Round(float64(len(out.Frames)-1)/out.Dur*1000) / 1000
	}
	out.Bands = cueBands(out.Frames, out.Dur, cueBandStep)
	return out
}

// cueBands 逐帧负载聚合成 step 秒的码率带（kbps），仅用于审计/排查。
func cueBands(fr []cueFrame, dur, step float64) []float64 {
	if dur <= 0 || step <= 0 {
		return nil
	}
	n := int(math.Ceil(dur/step)) + 1
	out := make([]float64, n)
	for _, f := range fr {
		i := int(f.T / step)
		if i >= 0 && i < n {
			out[i] += float64(f.B) * 8 / step / 1000
		}
	}
	return out
}

func cueMedian(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	c := append([]float64(nil), v...)
	sort.Float64s(c)
	return c[len(c)/2]
}

func grayMeanAbsDiff(a, b []byte) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 255
	}
	sum := 0
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		sum += d
	}
	return float64(sum) / float64(len(a))
}

// minDistTo 返回一帧到参考帧集合的最小 MAD（参考集为空时返回 255，即「不像」）。
func minDistTo(f []byte, ref [][]byte) float64 {
	best := math.MaxFloat64
	for _, r := range ref {
		if d := grayMeanAbsDiff(f, r); d < best {
			best = d
		}
	}
	if math.IsInf(best, 1) {
		return 255
	}
	return best
}

// decodeGray 把 TS 解码成 W×H 灰度帧；dur<=0 表示解到末尾。
func (p *Parser) decodeGray(ctx context.Context, tsPath string, from, dur float64) ([][]byte, error) {
	args := []string{"-hide_banner", "-v", "quiet", "-threads", "4"}
	if from > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", from))
	}
	args = append(args, "-i", tsPath)
	if dur > 0 {
		args = append(args, "-t", fmt.Sprintf("%.3f", dur))
	}
	args = append(args, "-an", "-map", "0:v:0",
		"-vf", fmt.Sprintf("scale=%d:%d", cueTrimW, cueTrimH),
		"-pix_fmt", "gray", "-f", "rawvideo", "-")
	cmd, err := mediaCommand(ctx, "ffmpeg", args...)
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	frameSize := cueTrimW * cueTrimH
	out := make([][]byte, 0, 600)
	buf := make([]byte, frameSize)
	for {
		if _, err := io.ReadFull(stdout, buf); err != nil {
			break
		}
		cp := make([]byte, frameSize)
		copy(cp, buf)
		out = append(out, cp)
	}
	if err := cmd.Wait(); err != nil && len(out) == 0 {
		return nil, fmt.Errorf("解码失败: %v %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func writeTempTS(raw []byte) (string, error) {
	f, err := os.CreateTemp("", "qcb-cue-*.ts")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}
