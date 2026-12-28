package core

// range_blockcache.go：候选块的「缩略帧缓存」。
//
// 为什么需要：部分源站（实测 xgplay17）一条 40 分钟的片只有 2 个候选块，但每块要下 20–38MB
// 才能解出 27s 的 32×18 灰度帧。模板调参、重建扫描记录、换片重扫时如果每次都重新下载，
// 用户侧就是「每改一次要等一分钟」。
//
// 缓存键只跟**内容**有关（逐段 ETag/长度，拿不到就用前 64KB 哈希），与模板/算法版本无关：
// 内容不变 → 缩略帧不变 → 可以直接复用；内容变了 → 键变，自然失效，不会误用。

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const rangeBlockCacheVersion = "blk-v1"

type rangeBlockCacheMeta struct {
	Version    string  `json:"version"`
	Key        string  `json:"key"`
	FrameCount int     `json:"frame_count"`
	FPS        float64 `json:"fps"`
	SegFrames  []int   `json:"seg_frames"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
}

func (p *Parser) blockCacheDir(subdir string) string {
	sub := strings.Trim(strings.ReplaceAll(subdir, "\\", "/"), "/")
	if sub == "" {
		sub = "_"
	}
	return filepath.Join(p.Cache.Dir, filepath.FromSlash(sub), "blocks")
}

// rangeBlockCacheOn 控制块级缩略帧缓存。默认开启；
// 设 QCB_RANGE_BLOCK_CACHE=off/0/false 可关闭（用于需要「零额外请求」的对照实验/单测）。
// 每次调用都读环境变量：单测用 t.Setenv 关掉它时，包初始化早已跑完，缓存的开关会失灵。
func rangeBlockCacheOn() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("QCB_RANGE_BLOCK_CACHE"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// rangeBlockCacheKey 用逐段内容签名算块级缓存键；任一签名缺失就返回空（不缓存，避免误用）。
func rangeBlockCacheKey(sigs map[int]string, blk rangeBlock) string {
	parts := make([]string, 0, blk.End-blk.Start+1)
	for pos := blk.Start; pos <= blk.End; pos++ {
		sig, ok := sigs[pos]
		if !ok || sig == "" {
			return ""
		}
		parts = append(parts, sig)
	}
	h := sha1.Sum([]byte("block|" + strings.Join(parts, "||")))
	return hex.EncodeToString(h[:])
}

// loadRangeBlockCache 读回缩略帧；命中且尺寸自洽才算命中。
func (p *Parser) loadRangeBlockCache(subdir, key string) (*rangeBlockMedia, bool) {
	if key == "" || p.Cache == nil {
		return nil, false
	}
	dir := p.blockCacheDir(subdir)
	metaPath := filepath.Join(dir, key+".json")
	rawPath := filepath.Join(dir, key+".raw")
	b, err := os.ReadFile(metaPath)
	if err != nil || len(b) == 0 {
		return nil, false
	}
	var meta rangeBlockCacheMeta
	if json.Unmarshal(b, &meta) != nil || meta.Version != rangeBlockCacheVersion {
		return nil, false
	}
	w, h := meta.Width, meta.Height
	if w <= 0 || h <= 0 {
		w, h = templateThumbW, templateThumbH
	}
	n := w * h
	if meta.FrameCount <= 0 || len(meta.SegFrames) == 0 {
		return nil, false
	}
	frames, err := os.ReadFile(rawPath)
	if err != nil || len(frames) != meta.FrameCount*n {
		return nil, false
	}
	sum := 0
	for _, c := range meta.SegFrames {
		sum += c
	}
	if sum != meta.FrameCount {
		return nil, false
	}
	return &rangeBlockMedia{Frames: frames, FrameCount: meta.FrameCount, FPS: meta.FPS, SegFrames: meta.SegFrames}, true
}

// saveRangeBlockCache 写回缩略帧（先写 tmp 再 rename，避免半份文件）。
func (p *Parser) saveRangeBlockCache(subdir, key string, media *rangeBlockMedia) error {
	if key == "" || p.Cache == nil || media == nil || media.FrameCount <= 0 {
		return nil
	}
	dir := p.blockCacheDir(subdir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	meta := rangeBlockCacheMeta{
		Version: rangeBlockCacheVersion, Key: key,
		FrameCount: media.FrameCount, FPS: media.FPS, SegFrames: media.SegFrames,
		Width: templateThumbW, Height: templateThumbH,
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, key+".json"), b); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, key+".raw"), media.Frames)
}

func writeFileAtomic(path string, data []byte) error {
	tmp := fmt.Sprintf("%s.tmp%d", path, os.Getpid())
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
