package core

// 汇总：把各实验的 JSON 产物拼成报告用的总表，并补测「片源 B（DISC 极密）扫描成本放大」。
//
//	go test ./internal/core -run TestBenchSummary -v -timeout 1200s

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func TestBenchSummary(t *testing.T) {
	outDir := bxOut(t, "")
	sum := map[string]any{}

	load := func(name string, v any) {
		p := filepath.Join(outDir, name)
		if err := jsonUnmarshalFile(p, v); err != nil {
			t.Logf("跳过 %s：%v", name, err)
		}
	}
	var ledgerA map[string]any
	load("ledger/ledger_A.json", &ledgerA)
	var exp1 []map[string]any
	load("exp1/exp1_modes.json", &exp1)
	var fpsSrc []map[string]any
	load("exp1/fps_sources.json", &fpsSrc)
	var exp2 []map[string]any
	load("exp2/frame_check.json", &exp2)
	var exp3 []map[string]any
	load("exp3/decode_granularity.json", &exp3)
	var audioCorr map[string]any
	load("exp3/audio_corr.json", &audioCorr)
	var exp4 map[string]any
	load("exp4/gate_features.json", &exp4)
	var exp5 []map[string]any
	load("exp5/concurrency.json", &exp5)
	var exp6 map[string]any
	load("exp6/cachekey.json", &exp6)
	var exp7 map[string]any
	load("exp7/prewarm.json", &exp7)
	var exp8 []map[string]any
	load("exp8/hwaccel.json", &exp8)
	var accept map[string]any
	load("accept/frame_audio_match.json", &accept)
	var player map[string]any
	load("accept/hls_player.json", &player)
	var replay []map[string]any
	load("net/replay_vs_real.json", &replay)
	var netProf []map[string]any
	load("net/net_profile.json", &netProf)

	sum["ledgerA"] = ledgerA
	sum["exp1_modes"] = exp1
	sum["fps_sources"] = fpsSrc
	sum["exp2_frame_check"] = exp2
	sum["exp3_granularity"] = exp3
	sum["audio_corr"] = audioCorr
	sum["exp4_gates"] = exp4
	sum["exp5_concurrency"] = exp5
	sum["exp6_cachekey"] = exp6
	sum["exp7_prewarm"] = exp7
	sum["exp8_hwaccel"] = exp8
	sum["accept_frame_audio"] = accept
	sum["accept_player"] = player
	sum["net_replay_vs_real"] = replay
	sum["net_profile"] = netProf

	// ---------- 片源 B：DISC 极密导致扫描面放大到全片 ----------
	cB := bxLoadCorpus(t, "B")
	srcB := bxDir(t, "srcB")
	segs := make([]Segment, len(cB.Segs))
	for i, s := range cB.Segs {
		segs[i] = Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc}
	}
	blocks := shortDiscBlocks(segs, rangeMaxBlockSec)
	totalBytes := 0
	fetchSum := 0.0
	for _, s := range cB.Segs {
		totalBytes += s.Bytes
		fetchSum += s.FetchMs
	}
	// 抽 12 段本地解码，估每段 CPU 成本
	step := len(cB.Segs) / 12
	decSum := 0.0
	decN := 0
	for i := 0; i < len(cB.Segs) && decN < 12; i += maxInt(step, 1) {
		s := cB.Segs[i]
		if s.File == "" {
			continue
		}
		_, _, _, d := bxFramesRaw(t, filepath.Join(srcB, s.File))
		decSum += ms(d)
		decN++
	}
	perDec := decSum / float64(maxInt(decN, 1))
	perFetch := fetchSum / float64(maxInt(len(cB.Segs), 1))
	type filmB struct {
		Segs          int     `json:"segs"`
		Blocks        int     `json:"blocks"`
		ScannedBlocks int     `json:"scanned_blocks"`
		ScannedSegs   int     `json:"scanned_segs"`
		TotalMB       float64 `json:"total_mb"`
		PerSegFetchMs float64 `json:"per_seg_fetch_ms"`
		PerSegDecodeMs float64 `json:"per_seg_decode_ms"`
		SeqWallS      float64 `json:"seq_wall_s"`
		Par4WallS     float64 `json:"par4_wall_s"`
		ScannerRatio  float64 `json:"scanned_ratio"`
	}
	fb := filmB{Segs: len(cB.Segs), Blocks: len(bxBlockList(cB.Segs)), ScannedBlocks: len(blocks),
		TotalMB: round3(float64(totalBytes) / 1e6), PerSegFetchMs: round3(perFetch), PerSegDecodeMs: round3(perDec)}
	for _, b := range blocks {
		fb.ScannedSegs += b.End - b.Start + 1
	}
	fb.ScannerRatio = round3(float64(fb.ScannedSegs) / float64(fb.Segs))
	fb.SeqWallS = round3(float64(fb.ScannedSegs) * (perFetch + perDec) / 1000)
	fb.Par4WallS = round3(float64(fb.ScannedSegs) * (perFetch/4 + perDec/3.2) / 1000) // 实测并发收益：抓取 4x、解码 3.2x
	t.Logf("片源 B：%d 段 / %d 块，其中 %d 块（%d 段，%.0f%%）进入扫描；总计 %.0fMB；"+
		"每段抓取 %.0fms、解码 %.0fms → 串行 %.1fs，4 并发约 %.1fs",
		fb.Segs, fb.Blocks, fb.ScannedBlocks, fb.ScannedSegs, fb.ScannerRatio*100, fb.TotalMB,
		fb.PerSegFetchMs, fb.PerSegDecodeMs, fb.SeqWallS, fb.Par4WallS)
	sum["filmB_scan"] = fb

	// ---------- 打印对照表 ----------
	fmt.Println("=== 实验1：进程粒度 ===")
	for _, r := range exp1 {
		fmt.Printf("  %-28s 进程=%-3v 墙钟=%-8v 帧=%v 与基线一致=%v %v\n", r["mode"], r["processes"],
			r["wall_ms"], r["frames"], r["identical_to_baseline"], r["note"])
	}
	fmt.Println("=== 实验1：帧率来源 ===")
	probeSum, goSum := 0.0, 0.0
	spsOK := 0
	for _, r := range fpsSrc {
		probeSum += r["ffprobe_ms"].(float64)
		goSum += r["go_parse_ms"].(float64)
		if r["sps_fps"].(float64) == r["ffprobe_fps"].(float64) {
			spsOK++
		}
	}
	fmt.Printf("  段数=%d ffprobe 合计 %.0fms / Go 解析合计 %.0fms（%.2fms/段），SPS 帧率与 ffprobe 一致 %d/%d\n",
		len(fpsSrc), probeSum, goSum, goSum/float64(maxInt(len(fpsSrc), 1)), spsOK, len(fpsSrc))
	fmt.Println("=== 实验2：帧数校验 ===")
	for _, r := range exp2 {
		fmt.Printf("  %-22s 期望=%-4v count_frames=%-5v(%.0fms) count_packets=%-5v(%.0fms) Go切片=%-5v(%.1fms)\n",
			r["case"], r["truth_frames"], r["count_frames"], num(r["count_frames_ms"]), r["count_packets"],
			num(r["count_packets_ms"]), r["go_slice_frames"], num(r["go_ms"]))
	}
	fmt.Println("=== 实验3：解码粒度 ===")
	for _, r := range exp3 {
		fmt.Printf("  块%v(%v) %-10v %8.0fms 帧=%-5v 命中=%-5v 起偏=%-4v %v\n", r["block"], r["label"], r["mode"],
			num(r["ms"]), r["frames"], r["detected"], r["start_frame_err"], r["note"])
	}
	fmt.Println("=== 实验4：零解码闸门（AUC）===")
	if feats, ok := exp4["features"].([]any); ok {
		for _, f := range feats {
			m := f.(map[string]any)
			fmt.Printf("  %-20s AUC(A)=%.3f AUC(B)=%.3f %v | 训A留B TPR=%.2f FPR=%.2f | 训B留A TPR=%.2f FPR=%.2f\n",
				m["feature"], num(m["auc_on_A"]), num(m["auc_on_B"]), m["direction"],
				num(m["tpr_holdB"]), num(m["fpr_holdB"]), num(m["tpr_holdA"]), num(m["fpr_holdA"]))
		}
	}
	fmt.Println("=== 实验5：并发 ===")
	for _, r := range exp5 {
		fmt.Printf("  %-14v cores=%-2v workers=%-2v ffmpeg-thr=%-2v 墙钟=%.0fms\n", r["strategy"], r["cores"],
			r["workers"], r["ffmpeg_threads"], num(r["wall_ms"]))
	}
	fmt.Println("=== 实验6：缓存键 ===")
	if m, ok := exp6["agg"].(map[string]any); ok {
		fmt.Printf("  链接=%v 去重=%v 去query=%v 折叠镜像=%v 命中率 %.3f/%.3f/%.3f\n", m["total_links"],
			m["raw_distinct"], m["no_query_distinct"], m["no_query_fold_distinct"],
			num(m["hit_rate_raw"]), num(m["hit_rate_normalized"]), num(m["hit_rate_folded"]))
	}
	fmt.Println("=== 实验7：预热 ===")
	fmt.Printf("  L0 冷=%.0fms L1 字节预热=%.0fms L2 已物化=%.3fms 真实网络冷=%.0fms\n",
		num(exp7["L0_cold_local_ms"]), num(exp7["L1_bytes_prewarmed_ms"]),
		num(exp7["L2_materialized_ms"]), num(exp7["real_network_cold_ms"]))
	fmt.Println("=== 实验8：硬件加速 ===")
	for _, r := range exp8 {
		fmt.Printf("  %-24v %.0fms 帧=%v 成功=%v %v\n", r["name"], num(r["ms"]), r["frames"], r["ok"], r["out"])
	}
	fmt.Println("=== 网络 vs CPU ===")
	for _, r := range replay {
		fmt.Printf("  %-16v 墙钟=%.0fms 抓取=%.0fms 解码=%.0fms 匹配=%.0fms\n", r["name"], num(r["wall_ms"]),
			num(r["fetch_ms"]), num(r["decode_ms"]), num(r["match_ms"]))
	}
	fmt.Println("=== 验收 ===")
	fmt.Printf("  逐帧最近邻：单调=%v 首帧=%v→期望%v 末帧=%v→期望%v 平均差=%.2f 最大=%.2f\n",
		accept["monotonic"], accept["first_map"], accept["expect_first"], accept["last_map"],
		accept["expect_last"], num(accept["mean_diff"]), num(accept["max_diff"]))
	fmt.Printf("  音频偏移=%.3fs  播放器=%v\n", num(accept["audio_offset_s"]), player["raw"])
	_ = sort.Ints
	_ = time.Now
	bxWriteJSON(t, filepath.Join(outDir, "summary.json"), sum)
	t.Logf("汇总写入 %s", filepath.Join(outDir, "summary.json"))
}

func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	}
	return 0
}

var _ = os.Remove
