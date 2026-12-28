package core

// 实验 3：解码粒度（全帧 / 仅关键帧 / 局部窗口 / 仅音频）的成本与帧级精度。
// 实验 4：候选块零解码闸门（Content-Length/码率、EXTINF、URL 族、PID/PMT/SPS 差异、AAC 帧能量）
//         能否分开真广告块与普通块——用两部片分训练/留出，报 AUC 与阈值下的漏判/误判。
//
//	go test ./internal/core -run 'TestBenchExp34' -v -timeout 1800s

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// bxDecodeCustom 自定义输入/输出参数解码成 32x18 灰度帧。
func bxDecodeCustom(t *testing.T, path string, inArgs, outArgs []string) ([]byte, int, time.Duration) {
	vf := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,format=gray",
		templateThumbW, templateThumbH, templateThumbW, templateThumbH)
	args := []string{"-hide_banner", "-v", "error"}
	args = append(args, inArgs...)
	args = append(args, "-i", path, "-map", "0:v:0", "-an")
	args = append(args, outArgs...)
	args = append(args, "-vf", vf)
	args = append(args, videoFPSArgs(bxFFmpegPath(t))...)
	args = append(args, "-f", "rawvideo", "pipe:1")
	cmd := exec.Command(bxFFmpegPath(t), args...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	start := time.Now()
	out, err := cmd.Output()
	d := time.Since(start)
	if err != nil {
		t.Logf("decode custom %s %v: %v %s", path, inArgs, err, errBuf.String())
		return nil, 0, d
	}
	return out, len(out) / (templateThumbW * templateThumbH), d
}

func TestBenchExp34(t *testing.T) {
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	tplPath := filepath.Join(bxOut(t, "ledger"), "template_filmA.json")
	var tpl AdTemplate
	if err := jsonUnmarshalFile(tplPath, &tpl); err != nil {
		t.Fatalf("模板: %v", err)
	}
	fps := tpl.FPS
	blocks := bxCandidateBlocks(t, c)

	// 真值：候选块 0/1 是广告（同素材重复，跨块平均差 6.88），块 2 是正片（差 46）
	labels := map[int]string{0: "ad", 1: "ad", 2: "body"}

	outDir := bxOut(t, "exp3")
	type modeRow struct {
		Block     int     `json:"block"`
		From      int     `json:"from"`
		To        int     `json:"to"`
		Label     string  `json:"label"`
		Mode      string  `json:"mode"`
		Ms        float64 `json:"ms"`
		Frames    int     `json:"frames"`
		Detected  bool    `json:"detected"`
		StartErr  int     `json:"start_frame_err"`
		EndErr    int     `json:"end_frame_err"`
		Precision float64 `json:"precision"`
		Recall    float64 `json:"recall"`
		Note      string  `json:"note,omitempty"`
	}
	rows := []modeRow{}
	audioByBlock := map[int][]int16{}

	// 短模板（前 6s）：用于「粗粒度解码能不能发现广告」与匹配成本曲线，
	// 完整模板（28.52s）只在全帧模式下有意义（在线算法就要求解码长度 ≥ 广告长度）。
	short := AdTemplate{ID: "short6s", Version: 1, Width: tpl.Width, Height: tpl.Height,
		FPS: tpl.FPS, FrameCount: 150, Duration: 6.0, SampleEvery: tpl.SampleEvery}
	for _, s := range tpl.Samples {
		if s.Time < 6.0 {
			short.Samples = append(short.Samples, s)
		}
	}
	short.FrameCount = int(math.Round(short.Duration * fps))
	var shortMs []float64

	for bi, blk := range blocks {
		from, to := c.Segs[blk[0]].Idx, c.Segs[blk[1]].Idx
		label := labels[bi]
		// 拼接块的本地文件（pipe 解码用）：写一个临时 ts
		var parts [][]byte
		for i := blk[0]; i <= blk[1]; i++ {
			parts = append(parts, bxReadFile(t, srcDir, c.Segs[i].File))
		}
		blockBytes := bxConcat(parts...)
		blockPath := filepath.Join(outDir, fmt.Sprintf("block%d_%d-%d.ts", bi, from, to))
		_ = os.WriteFile(blockPath, blockBytes, 0644)

		// ---------- 模式 1：全帧（基线） ----------
		full, nFull, dFull := bxDecodeCustom(t, blockPath, nil, nil)
		st, sc, ok := MatchAdTemplate(&tpl, full, nFull, fps)
		adLen := int(math.Round(tpl.Duration * fps))
		tShort := time.Now()
		stS, scS, okS := MatchAdTemplate(&short, full, nFull, fps)
		shortMs = append(shortMs, ms(time.Since(tShort)))
		truth := []bxSpan{}
		if label == "ad" {
			truth = []bxSpan{{Start: 0, End: nFull}}
		}
		pred := []bxSpan{}
		if ok {
			pred = []bxSpan{{Start: st, End: st + adLen}}
			if pred[0].End > nFull {
				pred[0].End = nFull
			}
		}
		p, r, _, _, _ := bxPRExact(truth, pred)
		rows = append(rows, modeRow{Block: bi, From: from, To: to, Label: label, Mode: "全帧", Ms: ms(dFull),
			Frames: nFull, Detected: ok, StartErr: absInt(st), EndErr: absInt(st+adLen-nFull),
			Precision: round3(p), Recall: round3(r),
			Note: fmt.Sprintf("28.5s模板 score=%.2f | 6s短模板 命中=%v 起始帧=%d score=%.2f", sc, okS, stS, scS)})
		t.Logf("块%d(%s) 全帧：%d 帧 %.0fms | 28.5s模板命中=%v 起始帧=%d 分数=%.2f P=%.2f R=%.2f | 6s模板命中=%v 起始=%d 分数=%.2f",
			bi, label, nFull, ms(dFull), ok, st, sc, p, r, okS, stS, scS)

		// ---------- 模式 2：仅关键帧 ----------
		kf, nKF, dKF := bxDecodeCustom(t, blockPath, []string{"-skip_frame", "nokey"}, nil)
		_, _, kfOk := MatchAdTemplate(&short, kf, nKF, fps)
		kfNote := fmt.Sprintf("关键帧 %d 帧（平均 GOP %.1fs），模板匹配需要 ≥%d 帧 → 不可用",
			nKF, float64(nFull)/math.Max(float64(nKF), 1)/fps, short.FrameCount)
		rows = append(rows, modeRow{Block: bi, From: from, To: to, Label: label, Mode: "仅关键帧", Ms: ms(dKF),
			Frames: nKF, Detected: kfOk, Note: kfNote})
		t.Logf("块%d 仅关键帧：%d 帧 %.0fms（全帧 %d 帧 %.0fms）", bi, nKF, ms(dKF), nFull, ms(dFull))

		// ---------- 模式 3：局部窗口（首 8s 全帧 + 尾 8s 全帧） ----------
		head, nHead, dHead := bxDecodeCustom(t, blockPath, nil, []string{"-t", "8"})
		stH, scH, okH := MatchAdTemplate(&short, head, nHead, fps)
		tail, _, dTail := bxDecodeCustom(t, blockPath, []string{"-ss", fmt.Sprintf("%.3f", float64(nFull)/fps-3)},
			[]string{"-t", "3"})
		_ = tail
		rows = append(rows, modeRow{Block: bi, From: from, To: to, Label: label, Mode: "首8s窗口",
			Ms: ms(dHead), Frames: nHead, Detected: okH,
			StartErr: absInt(stH), Note: fmt.Sprintf("6s模板 score=%.2f；尾窗 %.0fms", scH, ms(dTail))})
		t.Logf("块%d 首8s：%d 帧 %.0fms 命中=%v 起始=%d 分数=%.2f（尾3s %.0fms）",
			bi, nHead, ms(dHead), okH, stH, scH, ms(dTail))

		// ---------- 模式 4：仅音频 ----------
		pcm, dAudio := bxAudioPCM(t, blockPath, 8000)
		audioByBlock[bi] = pcm
		rows = append(rows, modeRow{Block: bi, From: from, To: to, Label: label, Mode: "仅音频",
			Ms: ms(dAudio), Frames: len(pcm) / 8000, Detected: false,
			Note: fmt.Sprintf("PCM %.1fs，无帧级边界能力", float64(len(pcm))/8000)})
		t.Logf("块%d 音频：%.0fms %.1fs PCM", bi, ms(dAudio), float64(len(pcm))/8000)

	}
	bxWriteJSON(t, filepath.Join(outDir, "decode_granularity.json"), rows)

	// 音频跨块相关性：广告位之间应强相关，广告 vs 正片应弱
	a0, a1, a2 := audioByBlock[0], audioByBlock[1], audioByBlock[2]
	off01 := bxAudioOffset(a0, a1, 8000, 2.0)
	off02 := bxAudioOffset(a0, a2, 8000, 2.0)
	t.Logf("音频互相关最佳偏移：广告0 vs 广告1 = %.3fs（期望≈0，证明同素材）；广告0 vs 正片2 = %.3fs", off01, off02)
	// 相关性强度（归一化互相关峰值）
	corr00 := bxNormCorr(a0, a0, 8000, 0.5) // 自相关=1.0 作为方法自检
	corr01 := bxNormCorr(a0, a1, 8000, 2.0)
	corr02 := bxNormCorr(a0, a2, 8000, 2.0)
	t.Logf("归一化互相关峰值：自检(0vs0)=%.3f | 广告0 vs 广告1=%.3f | 广告0 vs 正片2=%.3f",
		corr00, corr01, corr02)
	bxWriteJSON(t, filepath.Join(outDir, "audio_corr.json"), map[string]any{
		"self": corr00, "ad0_ad1": corr01, "ad0_body2": corr02,
		"off_ad0_ad1_s": off01, "off_ad0_body2_s": off02,
		"short_template_match_ms": shortMs,
	})

	bxExp4Gates(t, c)
}

// ---------------------------------------------------------------- 实验 4

// bxFeatRow 是一个片段的可测量特征（全部来自零解码 / 轻量解码）。
type bxFeatRow struct {
	Film     string  `json:"film"`
	Seg      int     `json:"seg"`
	Label    string  `json:"label"`
	Dur      float64 `json:"dur"`
	Bytes    int     `json:"bytes"`
	Kbps     float64 `json:"kbps"`
	DurDev   float64 `json:"dur_dev"`
	HostChg  int     `json:"host_chg"`
	DirChg   int     `json:"dir_chg"`
	PIDs     int     `json:"pids"`
	PMTID    int     `json:"pmt_id"`
	VideoPID int     `json:"video_pid"`
	AudioPID int     `json:"audio_pid"`
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	Profile  int     `json:"profile"`
	Level    int     `json:"level"`
	SPSFPS   float64 `json:"sps_fps"`
	AudioHz  int     `json:"audio_hz"`
	AudioCh  int     `json:"audio_ch"`
	ADTSPerS float64 `json:"adts_per_s"`
	KeyGap   float64 `json:"key_gap"`
	NullRate float64 `json:"null_rate"`
	PESMax   int     `json:"pes_max"`
	CCAerr   int     `json:"cc_err"`
	DTSDesc  int     `json:"dts_nonmono"`
	KeyRate  float64 `json:"key_per_s"`
	AudioRMS float64 `json:"audio_rms"`
	ADTSExact float64 `json:"adts_vs_dur"`
}

// bxUrlFamily 计算每段的 host/目录相对「全片主流」的偏离标记。
func bxUrlFamily(segs []bxSeg) (hostChg, dirChg []int) {
	hostChg = make([]int, len(segs))
	dirChg = make([]int, len(segs))
	hostCnt := map[string]int{}
	dirCnt := map[string]int{}
	hosts := make([]string, len(segs))
	dirs := make([]string, len(segs))
	for i, s := range segs {
		u := s.URL
		h, d := "", "."
		if k := len("https://"); len(u) > k && u[:k] == "https://" {
			u2 := u[k:]
			for j := 0; j < len(u2); j++ {
				if u2[j] == '/' {
					h, d = u2[:j], u2[j:]
					break
				}
			}
		}
		if h == "" {
			h = "?"
		}
		hosts[i], dirs[i] = h, d
		hostCnt[h]++
		dirCnt[d]++
	}
	mainHost, mainDir, bn := "", "", 0
	for h, n := range hostCnt {
		if n > bn {
			mainHost, bn = h, n
		}
	}
	bn = 0
	for d, n := range dirCnt {
		if n > bn {
			mainDir, bn = d, n
		}
	}
	for i := range segs {
		if hosts[i] != mainHost {
			hostChg[i] = 1
		}
		if dirs[i] != mainDir {
			dirChg[i] = 1
		}
	}
	return
}

func modeDurOf(segs []bxSeg) float64 {
	m := map[float64]int{}
	for _, s := range segs {
		m[math.Round(s.Dur*100)/100]++
	}
	best, bn := 0.0, 0
	for d, n := range m {
		if n > bn || (n == bn && d < best) {
			best, bn = d, n
		}
	}
	return best
}

// bxFeatForFilm 为一部片的所有已落盘片段抽取特征。
func bxFeatForFilm(t *testing.T, name string, c *bxFilmCorpus, srcDir string, adSet map[int]bool) []bxFeatRow {
	t.Helper()
	hostChg, dirChg := bxUrlFamily(c.Segs)
	mode := modeDurOf(c.Segs)
	out := []bxFeatRow{}
	for i, s := range c.Segs {
		if s.File == "" {
			continue
		}
		raw := bxReadFile(t, srcDir, s.File)
		info := bxParseTS(raw)
		row := bxFeatRow{Film: name, Seg: s.Idx, Label: "body", Dur: s.Dur, Bytes: len(raw),
			HostChg: hostChg[i], DirChg: dirChg[i], PIDs: len(info.PIDs), PMTID: info.PMTPID,
			VideoPID: info.VideoPID, AudioPID: info.AudioPID, Width: info.Width, Height: info.Height,
			Profile: info.ProfileIDC, Level: info.LevelIDC, SPSFPS: info.FPSFromSPS,
			AudioHz: info.ADTSSampleHz, AudioCh: info.ADTSChannels, KeyGap: info.KeyPESPtsGap,
			NullRate: round3(info.NullRatio), PESMax: info.PESMaxSize, CCAerr: info.CCErr,
			DTSDesc: info.DTSDesc}
		if adSet[s.Idx] {
			row.Label = "ad"
		}
		if s.Dur > 0 {
			row.Kbps = round3(float64(len(raw)*8) / s.Dur / 1000)
			row.ADTSPerS = round3(float64(info.ADTSFrames) / s.Dur)
			row.KeyRate = round3(float64(info.Keyframes) / s.Dur)
			row.ADTSExact = round3(float64(info.ADTSFrames) / (s.Dur * 43.07))
		}
		row.DurDev = round3(math.Abs(s.Dur - mode))
		out = append(out, row)
	}
	return out
}

// bxAUC 计算单特征区分 ad/body 的 AUC。
func bxAUC(rows []bxFeatRow, get func(bxFeatRow) float64, higherIsAd bool) float64 {
	pos, neg := []float64{}, []float64{}
	for _, r := range rows {
		v := get(r)
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		if r.Label == "ad" {
			pos = append(pos, v)
		} else {
			neg = append(neg, v)
		}
	}
	if len(pos) == 0 || len(neg) == 0 {
		return math.NaN()
	}
	wins := 0.0
	for _, p := range pos {
		for _, n := range neg {
			if p > n {
				wins++
			} else if p == n {
				wins += 0.5
			}
		}
	}
	auc := wins / float64(len(pos)*len(neg))
	if !higherIsAd {
		auc = 1 - auc
	}
	return math.Round(auc*1000) / 1000
}

// bxBestThreshold 在训练集上按 Youden J 选阈值。
func bxBestThreshold(train []bxFeatRow, get func(bxFeatRow) float64, higherIsAd bool) (thr, tpr, fpr float64) {
	vals := []float64{}
	for _, r := range train {
		vals = append(vals, get(r))
	}
	sort.Float64s(vals)
	bestJ := -1.0
	for _, v := range vals {
		tp, fp, fn, tn := 0, 0, 0, 0
		for _, r := range train {
			pred := get(r) >= v
			if !higherIsAd {
				pred = get(r) <= v
			}
			if r.Label == "ad" {
				if pred {
					tp++
				} else {
					fn++
				}
			} else {
				if pred {
					fp++
				} else {
					tn++
				}
			}
		}
		sens, spec := float64(tp)/float64(maxInt(tp+fn, 1)), float64(tn)/float64(maxInt(tn+fp, 1))
		j := sens + spec - 1
		if j > bestJ {
			bestJ = j
			thr = v
			tpr, fpr = sens, 1-spec
		}
	}
	return
}

func bxExp4Gates(t *testing.T, cA *bxFilmCorpus) {
	cB := bxLoadCorpus(t, "B")
	srcB := bxDir(t, "srcB")
	outDir := bxOut(t, "exp4")

	// 片源 B 的人工标签（marks.json：142-147 判为广告）
	adB := map[int]bool{}
	for _, r := range bxLoadMarks(t, "v15.wsyzym3u8.com") {
		if len(r.Segs) == 0 {
			continue
		}
		// 取标记最多的那条（本项目实测为 571 段 / 6 段广告）
		if r.TotalSeg < 500 {
			continue
		}
		for _, s := range r.Segs {
			if s.Kind == "ad" {
				adB[s.Index] = true
			}
		}
	}
	t.Logf("片源 B 人工广告段：%v", sortedKeys(adB))

	// 片源 A：块 0/1 为广告（15 段中的 5 段），块 2 为正片
	adA := map[int]bool{}
	for bi, blk := range bxCandidateBlocks(t, cA) {
		if bi == 0 || bi == 1 {
			for i := blk[0]; i <= blk[1]; i++ {
				adA[cA.Segs[i].Idx] = true
			}
		}
	}
	featA := bxFeatForFilm(t, "A", cA, bxDir(t, "srcA"), adA)
	featB := bxFeatForFilm(t, "B", cB, srcB, adB)
	t.Logf("特征行数：A=%d（ad %d）B=%d（ad %d）", len(featA), countAd(featA), len(featB), countAd(featB))
	for _, fx := range []struct {
		n string
		f func(bxFeatRow) float64
	}{{"码率kbps", func(r bxFeatRow) float64 { return r.Kbps }},
		{"时长s", func(r bxFeatRow) float64 { return r.Dur }},
		{"ADTS帧率", func(r bxFeatRow) float64 { return r.ADTSPerS }},
		{"关键帧/s", func(r bxFeatRow) float64 { return r.KeyRate }}} {
		for _, film := range []struct {
			n    string
			rows []bxFeatRow
		}{{"A", featA}, {"B", featB}} {
			for _, lab := range []string{"ad", "body"} {
				vals := []float64{}
				for _, r := range film.rows {
					if r.Label == lab {
						vals = append(vals, fx.f(r))
					}
				}
				if len(vals) == 0 {
					continue
				}
				sort.Float64s(vals)
				t.Logf("  %s/%s %s：n=%d min=%.2f 中位=%.2f max=%.2f", film.n, lab, fx.n, len(vals),
					vals[0], vals[len(vals)/2], vals[len(vals)-1])
			}
		}
	}

	// 音频能量（AAC 帧能量，需轻量解码）：只对已落盘片段测
	for i := range featA {
		row := &featA[i]
		p := filepath.Join(bxDir(t, "srcA"), cA.Segs[bxSegIndexByID(cA, row.Seg)].File)
		pcm, _ := bxAudioPCM(t, p, 8000)
		row.AudioRMS = round3(rms(pcm))
	}
	for i := range featB {
		row := &featB[i]
		si := bxSegIndexByID(cB, row.Seg)
		if si < 0 || cB.Segs[si].File == "" {
			continue
		}
		p := filepath.Join(srcB, cB.Segs[si].File)
		pcm, _ := bxAudioPCM(t, p, 8000)
		row.AudioRMS = round3(rms(pcm))
	}

	feats := []struct {
		Name string
		Get  func(bxFeatRow) float64
		High bool
		Cost string
	}{
		{"码率kbps", func(r bxFeatRow) float64 { return r.Kbps }, true, "Content-Length 即可"},
		{"EXTINF偏离众数(s)", func(r bxFeatRow) float64 { return r.DurDev }, true, "纯 m3u8 算术"},
		{"URL host 变更", func(r bxFeatRow) float64 { return float64(r.HostChg) }, true, "纯 m3u8 字符串"},
		{"URL 目录变更", func(r bxFeatRow) float64 { return float64(r.DirChg) }, true, "纯 m3u8 字符串"},
		{"PID 数量", func(r bxFeatRow) float64 { return float64(r.PIDs) }, false, "TS 头，零解码"},
		{"PMT PID", func(r bxFeatRow) float64 { return float64(r.PMTID) }, true, "TS 头，零解码"},
		{"视频 PID", func(r bxFeatRow) float64 { return float64(r.VideoPID) }, true, "TS 头，零解码"},
		{"画幅宽", func(r bxFeatRow) float64 { return float64(r.Width) }, false, "SPS，零解码"},
		{"SPS profile", func(r bxFeatRow) float64 { return float64(r.Profile) }, false, "SPS，零解码"},
		{"SPS fps", func(r bxFeatRow) float64 { return r.SPSFPS }, false, "SPS，零解码"},
		{"音频采样率", func(r bxFeatRow) float64 { return float64(r.AudioHz) }, false, "ADTS 头，零解码"},
		{"ADTS 帧率", func(r bxFeatRow) float64 { return r.ADTSPerS }, false, "ADTS 头，零解码"},
		{"关键帧间隔(s)", func(r bxFeatRow) float64 { return r.KeyGap }, false, "切片头，零解码"},
		{"空包比例", func(r bxFeatRow) float64 { return r.NullRate }, false, "TS 头，零解码"},
		{"CC 错误数", func(r bxFeatRow) float64 { return float64(r.CCAerr) }, true, "TS 头，零解码"},
		{"PES 最大长度", func(r bxFeatRow) float64 { return float64(r.PESMax) }, false, "PES 头，零解码"},
		{"音频 RMS", func(r bxFeatRow) float64 { return r.AudioRMS }, true, "AAC 解码（轻）"},
	}
	type fRes struct {
		Feature   string  `json:"feature"`
		Cost      string  `json:"cost"`
		AUC_A     float64 `json:"auc_on_A"`
		AUC_B     float64 `json:"auc_on_B"`
		Dir       string  `json:"direction"`
		ThrAB     float64 `json:"thr_trainA"`
		TPR_B     float64 `json:"tpr_holdB"`
		FPR_B     float64 `json:"fpr_holdB"`
		ThrBA     float64 `json:"thr_trainB"`
		TPR_A     float64 `json:"tpr_holdA"`
		FPR_A     float64 `json:"fpr_holdA"`
	}
	res := []fRes{}
	for _, f := range feats {
		r := fRes{Feature: f.Name, Cost: f.Cost}
		// 统一按「值大 = 更像广告」计算原始 AUC；<0.5 表示方向相反
		r.AUC_A = bxAUC(featA, f.Get, true)
		r.AUC_B = bxAUC(featB, f.Get, true)
		high := r.AUC_A >= 0.5
		r.Dir = "高值=广告"
		if !high {
			r.Dir = "低值=广告"
		}
		thr, _, _ := bxBestThreshold(featA, f.Get, high)
		r.ThrAB = round3(thr)
		tpr, fpr := evalThr(featB, f.Get, thr, high)
		r.TPR_B, r.FPR_B = round3(tpr), round3(fpr)
		thr2, _, _ := bxBestThreshold(featB, f.Get, high)
		r.ThrBA = round3(thr2)
		tpr2, fpr2 := evalThr(featA, f.Get, thr2, high)
		r.TPR_A, r.FPR_A = round3(tpr2), round3(fpr2)
		res = append(res, r)
		t.Logf("%-18s AUC(A)=%.3f AUC(B)=%.3f %s | 阈A→留B: TPR=%.2f FPR=%.2f | 阈B→留A: TPR=%.2f FPR=%.2f",
			f.Name, r.AUC_A, r.AUC_B, r.Dir, r.TPR_B, r.FPR_B, r.TPR_A, r.FPR_A)
	}
	bxWriteJSON(t, filepath.Join(outDir, "gate_features.json"), map[string]any{
		"features": res, "rowsA": featA, "rowsB": featB,
	})

	// 组合规则：码率异常 + 关键帧/音频异常（保守：任一强特征即可）
	t.Logf("组合闸门（训练自 A）：码率<50%%众数 或 音频采样率变化 或 PID/PMT 变化 → 见报告")
}

func evalThr(rows []bxFeatRow, get func(bxFeatRow) float64, thr float64, high bool) (tpr, fpr float64) {
	tp, fp, fn, tn := 0, 0, 0, 0
	for _, r := range rows {
		pred := get(r) >= thr
		if !high {
			pred = get(r) <= thr
		}
		if r.Label == "ad" {
			if pred {
				tp++
			} else {
				fn++
			}
		} else {
			if pred {
				fp++
			} else {
				tn++
			}
		}
	}
	if tp+fn > 0 {
		tpr = float64(tp) / float64(tp+fn)
	}
	if fp+tn > 0 {
		fpr = float64(fp) / float64(fp+tn)
	}
	return
}

func countAd(rows []bxFeatRow) int {
	n := 0
	for _, r := range rows {
		if r.Label == "ad" {
			n++
		}
	}
	return n
}

func sortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

func rms(pcm []int16) float64 {
	if len(pcm) == 0 {
		return 0
	}
	s := 0.0
	for _, v := range pcm {
		s += float64(v) * float64(v)
	}
	return math.Sqrt(s / float64(len(pcm)))
}

// bxNormCorr 归一化互相关峰值（1=完全一致），用于判断两段音频是否同一素材。
func bxNormCorr(a, b []int16, rate int, maxLag float64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	dec := rate / 2000
	if dec < 1 {
		dec = 1
	}
	da := make([]float64, 0, len(a)/dec+1)
	for i := 0; i < len(a); i += dec {
		da = append(da, float64(a[i]))
	}
	db := make([]float64, 0, len(b)/dec+1)
	for i := 0; i < len(b); i += dec {
		db = append(db, float64(b[i]))
	}
	rate /= dec
	maxN := int(maxLag * float64(rate))
	best := math.Inf(-1)
	for lag := -maxN; lag <= maxN; lag++ {
		num, sa, sb, n := 0.0, 0.0, 0.0, 0
		for i := 0; i < len(da); i++ {
			j := i + lag
			if j < 0 || j >= len(db) {
				continue
			}
			num += da[i] * db[j]
			sa += da[i] * da[i]
			sb += db[j] * db[j]
			n++
		}
		if n < rate/10 || sa == 0 || sb == 0 {
			continue
		}
		c := num / math.Sqrt(sa*sb)
		if c > best {
			best = c
		}
	}
	if math.IsInf(best, -1) {
		return 0
	}
	return best
}
