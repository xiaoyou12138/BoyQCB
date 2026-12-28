package core

// TS 字节层面的零解码探测：帧率、逐段帧数、编码类型。
//
// 动因（S2）：readRangeBlock 原先对每段各跑一次 ffprobe（取帧率）+ 一次 ffmpeg（解码），
// 段数一多就是几十个进程。ffprobe 能给出的两个信号其实都躺在 TS 里，可以直接读：
//   - 帧率：H.264 SPS 的 VUI timing_info（time_scale / (2*num_units_in_tick)）；
//     部分源站不写 VUI，退一步用 PES DTS 间隔反推；
//   - 逐段帧数：数访问单元（H.264 = first_mb_in_slice==0 的 slice；HEVC = first_slice_segment_in_pic_flag==1）。
//
// 这里只读不判：任何解析不出来都返回 0/空，由调用方决定是保守失败还是走 ffprobe 兜底。
// HEVC 没有与 H.264 同构的 SPS VUI 解析路径，帧率一律走 DTS / ffprobe（见 range_pipe.go）。

import "math"

type tsProbe struct {
	Bytes      int
	VideoPID   int
	AudioPID   int
	Codec      string // h264 / hevc / ""
	Width      int
	Height     int
	HasPMT     bool
	SPSCount   int
	FPSFromSPS float64
	FPSFromDTS float64
	Frames     int
	Keyframes  int
	DTSSpan    float64
	Err        string
}

// FPS 返回可用的帧率：SPS VUI 优先，其次 PES DTS 间隔。0 表示都没读到。
func (t *tsProbe) FPS() float64 {
	if t == nil {
		return 0
	}
	if t.FPSFromSPS > 0 {
		return t.FPSFromSPS
	}
	return t.FPSFromDTS
}

func tsPESTime(b []byte) int64 {
	if len(b) < 5 {
		return -1
	}
	return int64(b[0]&0x0E)<<29 |
		int64(b[1]&0xFF)<<22 |
		int64(b[2]&0xFE)<<14 |
		int64(b[3]&0xFF)<<7 |
		int64(b[4]&0xFE)>>1
}

// probeTSStream 单段 TS 扫描：PAT/PMT → 视频 PID/编码 → 视频 ES 拼接 → NAL 计数与 SPS 帧率。
// 成本约为两次内存遍历（不解码、不调进程）。
func probeTSStream(b []byte) *tsProbe {
	out := &tsProbe{Bytes: len(b)}
	if len(b) < 188 || b[0] != 0x47 {
		out.Err = "不是 TS（sync 0x47 缺失）"
		return out
	}
	pmtPIDs := map[int]bool{}
	esTypes := map[int]int{}

	// ---- 第一遍：PAT / PMT，确定视频 PID 与编码类型
	for off := 0; off+188 <= len(b); off += 188 {
		if b[off] != 0x47 {
			off = tsResync(b, off)
			if off < 0 {
				break
			}
			continue
		}
		p := b[off : off+188]
		pid := int(p[1]&0x1F)<<8 | int(p[2])
		if !(pid == 0 || pmtPIDs[pid]) {
			continue
		}
		if p[1]&0x40 == 0 { // 只要 PUSI 包
			continue
		}
		afc := (p[3] >> 4) & 0x03
		if afc&1 == 0 {
			continue
		}
		payoff := 4
		if afc == 3 {
			payoff = 5 + int(p[4])
		}
		if payoff >= 188 {
			continue
		}
		sec := p[payoff:]
		if len(sec) < 4 {
			continue
		}
		ptr := int(sec[0])
		if 1+ptr+3 > len(sec) {
			continue
		}
		s := sec[1+ptr:]
		slen := int(s[1]&0x0F)<<8 | int(s[2])
		end := 3 + slen - 4 // 去掉 CRC32
		if end > len(s) {
			end = len(s)
		}
		switch s[0] {
		case 0x00: // PAT
			for i := 8; i+4 <= end; i += 4 {
				prog := int(s[i])<<8 | int(s[i+1])
				ppid := int(s[i+2]&0x1F)<<8 | int(s[i+3])
				if prog != 0 {
					pmtPIDs[ppid] = true
				}
			}
		case 0x02: // PMT
			if end <= 12 {
				continue
			}
			out.HasPMT = true
			pil := int(s[10]&0x0F)<<8 | int(s[11])
			for i := 12 + pil; i+5 <= end; {
				st := s[i]
				epid := int(s[i+1]&0x1F)<<8 | int(s[i+2])
				esl := int(s[i+3]&0x0F)<<8 | int(s[i+4])
				if st != 0 {
					esTypes[epid] = int(st)
				}
				if 5+esl <= 0 {
					break
				}
				i += 5 + esl
			}
		}
	}

	for pid, st := range esTypes {
		switch st {
		case 0x1B:
			if out.VideoPID == 0 {
				out.VideoPID, out.Codec = pid, "h264"
			}
		case 0x24:
			if out.VideoPID == 0 {
				out.VideoPID, out.Codec = pid, "hevc"
			}
		case 0x02:
			if out.VideoPID == 0 {
				out.VideoPID, out.Codec = pid, "mpeg2"
			}
		case 0x0F, 0x03, 0x04, 0x11:
			if out.AudioPID == 0 {
				out.AudioPID = pid
			}
		}
	}

	// ---- 第二遍：拼接视频 ES，并收集 PES 时间戳
	es := make([]byte, 0, len(b))
	firstDTS, lastDTS := int64(-1), int64(-1)
	dtsCount := 0
	vidPID := out.VideoPID
	for off := 0; off+188 <= len(b); off += 188 {
		if b[off] != 0x47 {
			off = tsResync(b, off)
			if off < 0 {
				break
			}
			continue
		}
		p := b[off : off+188]
		pid := int(p[1]&0x1F)<<8 | int(p[2])
		if vidPID != 0 && pid != vidPID {
			continue
		}
		afc := (p[3] >> 4) & 0x03
		if afc&1 == 0 {
			continue
		}
		payoff := 4
		if afc == 3 {
			payoff = 5 + int(p[4])
		}
		if payoff >= 188 {
			continue
		}
		payload := p[payoff:]
		if p[1]&0x40 != 0 { // PUSI：新 PES 头
			if len(payload) < 9 || payload[0] != 0 || payload[1] != 0 || payload[2] != 1 {
				continue
			}
			streamID := payload[3]
			if vidPID == 0 {
				if streamID < 0xE0 || streamID > 0xEF {
					continue
				}
				vidPID, out.VideoPID = pid, pid
				if out.Codec == "" {
					out.Codec = "h264" // ES 头判定留给 NAL 扫描
				}
			}
			hlen := int(payload[8])
			if len(payload) < 9+hlen {
				continue
			}
			if hlen >= 5 {
				dts := tsPESTime(payload[9:14])
				if hlen >= 10 {
					dts = tsPESTime(payload[14:19])
				}
				if dts >= 0 {
					dtsCount++
					if firstDTS < 0 || dts < firstDTS {
						firstDTS = dts
					}
					if dts > lastDTS {
						lastDTS = dts
					}
				}
			}
			payload = payload[9+hlen:]
		}
		es = append(es, payload...)
	}
	if out.VideoPID == 0 {
		out.Err = "未找到视频 PID"
		return out
	}

	switch out.Codec {
	case "hevc":
		scanHEVCNALs(es, out)
	default:
		scanH264NALs(es, out)
		if out.Frames == 0 && out.Codec == "h264" {
			// PMT 缺失或写错时，用 HEVC 口径再试一次（长度前缀解析）。
			var alt tsProbe
			scanHEVCNALs(es, &alt)
			if alt.Frames > 0 {
				out.Codec, out.Frames, out.Keyframes = "hevc", alt.Frames, alt.Keyframes
				out.FPSFromSPS = 0 // HEVC 不走 SPS VUI 同构解析
			}
		}
	}

	if firstDTS >= 0 && lastDTS > firstDTS && dtsCount > 1 {
		out.DTSSpan = float64(lastDTS-firstDTS) / 90000.0
		if out.DTSSpan > 0 {
			out.FPSFromDTS = math.Round(float64(dtsCount-1)/out.DTSSpan*1000) / 1000
		}
	}
	if out.Codec == "hevc" {
		out.FPSFromSPS = 0 // 无同构 SPS 解析，帧率交给 DTS / ffprobe
	}
	return out
}

func tsResync(b []byte, off int) int {
	j := off + 1
	for j+188 <= len(b) && b[j] != 0x47 {
		j++
	}
	if j+188 > len(b) {
		return -1
	}
	return j - 188
}

func tsRBSP(b []byte) []byte {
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

type tsBitReader struct {
	b   []byte
	pos int
}

func (r *tsBitReader) bit() uint32 {
	if r.pos/8 >= len(r.b) {
		r.pos++
		return 0
	}
	v := (r.b[r.pos/8] >> (7 - uint(r.pos%8))) & 1
	r.pos++
	return uint32(v)
}

func (r *tsBitReader) bits(n int) uint32 {
	var v uint32
	for i := 0; i < n; i++ {
		v = v<<1 | r.bit()
	}
	return v
}

func (r *tsBitReader) ue() uint32 {
	zeros := 0
	for r.bit() == 0 && zeros < 32 {
		zeros++
	}
	if zeros == 0 {
		return 0
	}
	return (1 << uint(zeros)) - 1 + r.bits(zeros)
}

// tsH264FirstMB 读 slice 头的 first_mb_in_slice（不解码）。
func tsH264FirstMB(nal []byte) (uint32, bool) {
	if len(nal) < 2 {
		return 0, false
	}
	r := &tsBitReader{b: tsRBSP(nal[1:])}
	return r.ue(), true
}

func scanH264NALs(es []byte, out *tsProbe) {
	for i := 0; i+4 < len(es); i++ {
		if es[i] != 0 || es[i+1] != 0 || es[i+2] != 1 {
			continue
		}
		nal := es[i+3] & 0x1F
		switch nal {
		case 7: // SPS
			out.SPSCount++
			if out.Width == 0 {
				lim := i + 3 + 4096 // SPS 只有几百字节，够用且不让 RBSP 复制整段 ES
				if lim > len(es) {
					lim = len(es)
				}
				if w, h, fps, ok := tsParseH264SPS(es[i+3 : lim]); ok {
					out.Width, out.Height, out.FPSFromSPS = w, h, fps
				}
			}
		case 1, 5: // 非 IDR / IDR slice
			// first_mb_in_slice 在 slice 头最前面，取 64 字节即可；
			// 不要传 es[i+3:]（那会让 tsRBSP 每次都复制剩下的整段 ES，O(n²)）。
			lim := i + 3 + 64
			if lim > len(es) {
				lim = len(es)
			}
			if firstMB, ok := tsH264FirstMB(es[i+3 : lim]); ok && firstMB == 0 {
				out.Frames++
				if nal == 5 {
					out.Keyframes++
				}
			}
		}
		i += 3
	}
}

// scanHEVCNALs 数 HEVC 画面。MPEG-TS 里的 H.265 是 Annex B 起始码字节流
// （长度前缀只用于 MP4/ISO BMFF），所以按 00 00 01 扫；找不到再退回长度前缀口径。
func scanHEVCNALs(es []byte, out *tsProbe) {
	for i := 0; i+5 < len(es); i++ {
		if es[i] != 0 || es[i+1] != 0 || es[i+2] != 1 {
			continue
		}
		typ := int(es[i+3]>>1) & 0x3F
		if typ <= 31 { // VCL：slice_segment_header 的第一位是 first_slice_segment_in_pic_flag
			if es[i+5]&0x80 != 0 {
				out.Frames++
			}
			if typ >= 16 && typ <= 21 { // IRAP
				out.Keyframes++
			}
		}
		i += 4
	}
	if out.Frames > 0 {
		return
	}
	// 兜底：长度前缀（某些封装/第三方工具会这么写进 TS）
	i := 0
	for i+6 <= len(es) {
		n := int(es[i])<<24 | int(es[i+1])<<16 | int(es[i+2])<<8 | int(es[i+3])
		if n <= 0 || i+4+n > len(es) {
			break
		}
		typ := int(es[i+4]>>1) & 0x3F
		if typ <= 31 && es[i+6]&0x80 != 0 {
			out.Frames++
		}
		i += 4 + n
	}
}

// tsParseH264SPS 只解宽高与 VUI 帧率（time_scale/(2*num_units_in_tick)）。
func tsParseH264SPS(nal []byte) (w, h int, fps float64, ok bool) {
	if len(nal) < 4 {
		return 0, 0, 0, false
	}
	r := &tsBitReader{b: tsRBSP(nal[1:])}
	profile := uint32(r.bits(8))
	r.bits(8)
	r.bits(8)
	r.ue() // seq_parameter_set_id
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
	r.ue() // log2_max_frame_num_minus4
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
	r.ue() // max_num_ref_frames
	r.bit()
	wMBs := r.ue() + 1
	hMaps := r.ue() + 1
	frameMbsOnly := r.bit()
	if frameMbsOnly == 0 {
		r.bit()
	}
	r.bit() // direct_8x8_inference_flag
	if r.bit() == 1 {
		r.ue()
		r.ue()
		r.ue()
		r.ue()
	}
	if r.bit() == 1 { // vui_parameters_present_flag
		if r.bit() == 1 { // aspect_ratio_info_present_flag
			if r.bits(8) == 255 {
				r.bits(16)
				r.bits(16)
			}
		}
		if r.bit() == 1 { // overscan_info_present_flag
			r.bit()
		}
		if r.bit() == 1 { // video_signal_type_present_flag
			r.bits(3)
			r.bit()
			if r.bit() == 1 {
				r.bits(8)
				r.bits(8)
				r.bits(8)
			}
		}
		if r.bit() == 1 { // chroma_loc_info_present_flag
			r.ue()
			r.ue()
		}
		if r.bit() == 1 { // timing_info_present_flag
			ticks := r.bits(32)
			scale := r.bits(32)
			if ticks > 0 && scale > 0 {
				fps = float64(scale) / (2.0 * float64(ticks))
			}
			r.bit() // fixed_frame_rate_flag
		}
	}
	w = int(wMBs) * 16
	h = int(hMaps) * 16 * (2 - int(frameMbsOnly))
	return w, h, math.Round(fps*1000) / 1000, true
}
