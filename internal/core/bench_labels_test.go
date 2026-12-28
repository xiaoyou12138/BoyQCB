package core

// 人工/交叉验证标签：把候选短块的帧拼成 PNG 联系表供人眼确认，
// 同时用「跨块重复素材」这一客观信号给出帧级对齐证据。
//
// go test ./internal/core -run TestBenchLabelA -v

import (
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func bxLoadCorpus(t *testing.T, name string) *bxFilmCorpus {
	t.Helper()
	path := filepath.Join(bxDir(t, "src"+name), "corpus.json")
	b := mustRead(t, path)
	var c bxFilmCorpus
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return &c
}

// bxContactSheet 把灰度缩略帧按时间顺序拼成一张 PNG（每帧放大 6 倍，每行 10 帧）。
func bxContactSheet(t *testing.T, out string, frames []byte, n, every int) {
	t.Helper()
	const w, h = 32, 18
	scale := 6
	cols := 10
	rows := (n/every)/cols + 1
	img := image.NewGray(image.Rect(0, 0, cols*w*scale+(cols+1)*2, rows*h*scale+(rows+1)*2))
	for i := range img.Pix {
		img.Pix[i] = 40
	}
	for k := 0; k*every < n; k++ {
		i := k * every
		cx := (k % cols) * (w*scale + 2)
		cy := (k / cols) * (h*scale + 2)
		for y := 0; y < h*scale; y++ {
			for x := 0; x < w*scale; x++ {
				v := frames[i*w*h+(y/scale)*w+(x/scale)]
				img.SetGray(cx+x, cy+y, color.Gray{Y: v})
			}
		}
	}
	f, err := os.Create(out)
	if err != nil {
		t.Fatalf("create %s: %v", out, err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatalf("png: %v", err)
	}
}

// bxBlockFrames 把块内各段帧顺序拼起来，返回帧数据、总帧数、每段帧数与起止帧号。
func bxBlockFrames(t *testing.T, srcDir string, segs []bxSeg, from, to int) ([]byte, int, []bxSpan, []int) {
	t.Helper()
	var all []byte
	spans := []bxSpan{}
	counts := []int{}
	off := 0
	for i := from; i <= to; i++ {
		s := segs[i]
		if s.File == "" {
			continue
		}
		fr, n, _, _ := bxFramesRaw(t, filepath.Join(srcDir, s.File))
		all = append(all, fr...)
		spans = append(spans, bxSpan{Start: off, End: off + n})
		counts = append(counts, n)
		off += n
	}
	return all, off, spans, counts
}

// bxBestAlign 在两段帧序列间找平均绝对差最小的对齐偏移。
func bxBestAlign(a []byte, na int, b []byte, nb int, maxShift int) (shift int, diff float64) {
	const npx = 32 * 18
	best, bestD := 0, math.MaxFloat64
	for s := -maxShift; s <= maxShift; s++ {
		sum, cnt := 0.0, 0
		for i := 0; i < na; i++ {
			j := i + s
			if j < 0 || j >= nb {
				continue
			}
			sum += bxThumbDiff(a[i*npx:(i+1)*npx], b[j*npx:(j+1)*npx])
			cnt++
		}
		if cnt < 10 {
			continue
		}
		d := sum / float64(cnt)
		if d < bestD {
			bestD, best = d, s
		}
	}
	return best, bestD
}

func TestBenchLabelA(t *testing.T) {
	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	outDir := bxOut(t, "labels")
	rawSegs := make([]Segment, len(c.Segs))
	for i, s := range c.Segs {
		rawSegs[i] = Segment{Idx: s.Idx, Dur: s.Dur, Disc: s.Disc, DiscPair: s.DiscPair}
	}
	blocks := shortDiscBlocks(rawSegs, rangeMaxBlockSec)

	// 按块输出：段元信息 + 联系表
	type blockDump struct {
		Block   int     `json:"block"`
		From    int     `json:"from"`
		To      int     `json:"to"`
		Dur     float64 `json:"dur"`
		Frames  int     `json:"frames"`
		Bytes   int     `json:"bytes"`
		Bitrate float64 `json:"kbps"`
		Sheet   string  `json:"sheet"`
		SegDur  []float64 `json:"seg_dur"`
		SegBytes []int    `json:"seg_bytes"`
	}
	dumps := []blockDump{}
	framesByBlock := map[int][]byte{}
	for bi, blk := range blocks {
		dur, bytes := 0.0, 0
		for i := blk.Start; i <= blk.End; i++ {
			dur += c.Segs[i].Dur
			bytes += c.Segs[i].Bytes
		}
		frames, n, spans, counts := bxBlockFrames(t, srcDir, c.Segs, blk.Start, blk.End)
		framesByBlock[bi] = frames
		_ = spans
		sheet := filepath.Join(outDir, fmt.Sprintf("A_block%d_%d-%d.png", bi, c.Segs[blk.Start].Idx, c.Segs[blk.End].Idx))
		bxContactSheet(t, sheet, frames, n, 25) // 约每秒一帧（25fps）
		sd := []float64{}
		sb := []int{}
		for i := blk.Start; i <= blk.End; i++ {
			sd = append(sd, c.Segs[i].Dur)
			sb = append(sb, c.Segs[i].Bytes)
		}
		dumps = append(dumps, blockDump{Block: bi, From: c.Segs[blk.Start].Idx, To: c.Segs[blk.End].Idx,
			Dur: round3(dur), Frames: n, Bytes: bytes, Bitrate: round3(float64(bytes*8) / dur / 1000),
			Sheet: filepath.Base(sheet), SegDur: sd, SegBytes: sb})
		t.Logf("块%d 段%d-%d %.1fs %d帧 %dKB %.0fkbps 帧分布=%v", bi, c.Segs[blk.Start].Idx, c.Segs[blk.End].Idx,
			dur, n, bytes/1024, float64(bytes*8)/dur/1000, counts)
	}

	// 跨块重复素材矩阵：同一广告素材在不同广告位重复出现 → 平均差极小
	type pair struct {
		A     int     `json:"a"`
		B     int     `json:"b"`
		Shift int     `json:"shift"`
		Diff  float64 `json:"diff"`
	}
	pairs := []pair{}
	keys := make([]int, 0, len(framesByBlock))
	for k := range framesByBlock {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			na := len(framesByBlock[keys[i]]) / (32 * 18)
			nb := len(framesByBlock[keys[j]]) / (32 * 18)
			sh, d := bxBestAlign(framesByBlock[keys[i]], na, framesByBlock[keys[j]], nb, 120)
			pairs = append(pairs, pair{A: keys[i], B: keys[j], Shift: sh, Diff: round3(d)})
			t.Logf("块%d vs 块%d: 最佳偏移 %d 帧, 平均灰度差 %.2f", keys[i], keys[j], sh, d)
		}
	}
	bxWriteJSON(t, filepath.Join(outDir, "filmA_blocks.json"),
		map[string]any{"blocks": dumps, "cross_block": pairs})
}
