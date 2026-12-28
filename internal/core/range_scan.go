package core

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 模板扫描结果持久化 + 后台队列。
//
// 段内模板匹配需要下载并解码候选短块里的整段 TS（几秒到几十秒），不能放在
// /api/clean 的同步请求路径上。流程：
//   - 解析时先查扫描记录（key = 链接 + 列表内容 + 模板 ID + 算法版本）；
//   - 命中就直接套用段内裁剪，解析仍是毫秒级；
//   - 未命中时先用旧的整段检测结果快速返回，并把扫描任务丢进后台队列；
//   - 后台扫完写回记录，并重建该 URL 的净化列表，下一次请求即得到段内精确版；
//   - 测试页预览（人工等待）仍同步扫描并写记录，之后的 /api/clean 直接命中。
type rangeScanRecord struct {
	Version       string              `json:"version"`
	Link          string              `json:"link"`
	Key           string              `json:"key"`
	ScannedAt     string              `json:"scanned_at"`
	Trims         map[int]SegmentTrim `json:"trims,omitempty"`
	Drops         []int               `json:"drops,omitempty"`
	RangeHits     []SegmentRange      `json:"range_hits,omitempty"`
	TemplateIDs   []string            `json:"template_ids,omitempty"`
	BlockSegments []int               `json:"block_segments,omitempty"`
	FallbackDrops []int               `json:"fallback_drops,omitempty"`
	Errors        []string            `json:"errors,omitempty"`
	// 码率闸门审计：关闭时两者为 nil，omitempty 保证记录 JSON 与旧版本逐字节相同。
	GateSkips []BlockGateSkip `json:"gate_skips,omitempty"`
	Gate      *RangeGateInfo  `json:"gate,omitempty"`
	// Prefilter 非 nil 表示该记录来自重复内容候选预筛的快速扫描（只覆盖候选块）。
	Prefilter *RangePrefilterInfo `json:"prefilter,omitempty"`
}

func (r *rangeScanRecord) toResult() *RangeDetectResult {
	if r == nil {
		return nil
	}
	return &RangeDetectResult{
		Trims: r.Trims, Drops: r.Drops, RangeHits: r.RangeHits, TemplateIDs: r.TemplateIDs,
		BlockSegments: r.BlockSegments, FallbackDrops: r.FallbackDrops, Errors: r.Errors,
		GateSkips: r.GateSkips, Gate: r.Gate, Prefilter: r.Prefilter,
	}
}

// rangeScanKey 由链接、播放列表内容、模板 ID 与算法版本共同决定：
// 模板/算法/片源内容变化时自动失效，与 m3u8 缓存键相互独立。
func rangeScanKey(link, content string, site *Site) string {
	h := md5.New()
	h.Write([]byte(RangeCleanVersion))
	h.Write([]byte("|"))
	h.Write([]byte(link))
	h.Write([]byte("|"))
	h.Write([]byte(content))
	for _, t := range site.AdTemplates {
		h.Write([]byte("|tpl:"))
		h.Write([]byte(t.ID))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (c *Cache) rangeScanPath(subdir, key string) string {
	sub := strings.Trim(strings.ReplaceAll(subdir, "\\", "/"), "/")
	if sub == "" {
		sub = "_"
	}
	return filepath.Join(c.Dir, filepath.FromSlash(sub), "scans", key+".json")
}

func (p *Parser) loadRangeScan(subdir, key string) (*rangeScanRecord, bool) {
	b, err := os.ReadFile(p.Cache.rangeScanPath(subdir, key))
	if err != nil || len(b) == 0 {
		return nil, false
	}
	var r rangeScanRecord
	if json.Unmarshal(b, &r) != nil || r.Version != RangeCleanVersion {
		return nil, false
	}
	return &r, true
}

func (p *Parser) saveRangeScan(subdir string, r *rangeScanRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := p.Cache.rangeScanPath(subdir, r.Key)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (p *Parser) saveRangeScanResult(subdir, link, key string, rr *RangeDetectResult) {
	rec := &rangeScanRecord{Version: RangeCleanVersion, Link: link, Key: key, ScannedAt: time.Now().Format(time.RFC3339)}
	if rr != nil {
		rec.Trims = rr.Trims
		rec.Drops = rr.Drops
		rec.RangeHits = rr.RangeHits
		rec.TemplateIDs = rr.TemplateIDs
		rec.BlockSegments = rr.BlockSegments
		rec.FallbackDrops = rr.FallbackDrops
		rec.Errors = rr.Errors
		rec.GateSkips = rr.GateSkips
		rec.Gate = rr.Gate
		rec.Prefilter = rr.Prefilter
	}
	_ = p.saveRangeScan(subdir, rec)
}

type rangeScanJob struct {
	p         *Parser
	link      string
	cacheBase string
	site      Site
	key       string
	base      string
	segs      []Segment
}

var (
	scanWorkerOnce sync.Once
	scanJobs       = make(chan *rangeScanJob, 128)
	scanPendingMu  sync.Mutex
	scanPending    = map[string]bool{}
)

// enqueueRangeScan 把模板扫描放到后台队列（按 key 去重，有界 2 个 worker）。
func (p *Parser) enqueueRangeScan(link string, site *Site, base, cacheBase, key string, segs []Segment) {
	scanPendingMu.Lock()
	if scanPending[key] {
		scanPendingMu.Unlock()
		return
	}
	scanPending[key] = true
	scanPendingMu.Unlock()

	scanWorkerOnce.Do(func() {
		for i := 0; i < 2; i++ {
			go rangeScanWorker()
		}
	})
	job := &rangeScanJob{
		p: p, link: link, cacheBase: cacheBase, site: *site, key: key, base: base,
		segs: append([]Segment(nil), segs...),
	}
	select {
	case scanJobs <- job:
	default:
		scanPendingMu.Lock()
		delete(scanPending, key)
		scanPendingMu.Unlock()
	}
}

// rangeScanPending 判断某个扫描键是否已排在后台队列/正在扫描。
// 调用方用它避免「后台还没扫完时，每个请求都再白跑一次同步预筛」。
func rangeScanPending(key string) bool {
	scanPendingMu.Lock()
	defer scanPendingMu.Unlock()
	return scanPending[key]
}

// hasRangeScanForLink 判断该站点下是否已经存在「这个链接」的扫描记录（任意扫描键）。
// 用于识别「净化缓存是异步扫描之前写出的旧列表」：这类缓存里段内广告还没去掉。
// 只统计该链接自己，不复用别的链接的结论（不同集广告位置不同）。
func (p *Parser) hasRangeScanForLink(subdir, link string) bool {
	if p == nil || p.Cache == nil {
		return false
	}
	dir := filepath.Dir(p.Cache.rangeScanPath(subdir, "x"))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil || len(b) == 0 {
			continue
		}
		var rec rangeScanRecord
		if json.Unmarshal(b, &rec) != nil {
			continue
		}
		if rec.Link == link && rec.Version == RangeCleanVersion {
			return true
		}
	}
	return false
}

func rangeScanWorker() {
	for job := range scanJobs {
		job.run()
	}
}

func (j *rangeScanJob) run() {
	defer func() {
		scanPendingMu.Lock()
		delete(scanPending, j.key)
		scanPendingMu.Unlock()
	}()
	rr := j.p.detectRangeAds(j.segs, &j.site, j.base)
	j.p.saveRangeScanResult(j.site.CacheSubdir, j.link, j.key, rr)
	// S5：段内裁剪已算出来 → 把「首个会被播放的裁剪段」放后台预物化。
	// 放在重建之前：重建要拉一遍播放列表（网络），这段时间正好用来编码。
	if rr != nil && len(rr.Trims) > 0 {
		j.p.enqueueTrimPrewarm(j.site.CacheSubdir, rr.Trims)
	}
	if j.cacheBase == "" {
		return
	}
	// 快速响应时写出的净化列表只有整段结果；扫描完成后重建为段内精确版本。
	//
	// 这里**不能**先 os.Remove 再 Clean：那段窗口里 /api/clean 的缓存文件不存在，
	// 播放器/浏览器正好此时取列表就会 404（实测出现过）。改成直接解析 + 原子覆盖
	// （parseWithOptions 会命中刚写好的扫描记录，不会重扫）。
	key := CacheKeyForSite(j.link, &j.site)
	oc, err := j.p.parseWithOptions(j.link, &j.site, parseOptions{cacheBase: j.cacheBase})
	if err != nil {
		StartSpan("range.rebuild").End("err", err.Error())
		return
	}
	if err := j.p.writeCleanOutcome(oc, &j.site, j.link, j.cacheBase, key, j.site.CacheSubdir); err != nil {
		StartSpan("range.rebuild").End("err", err.Error())
		return
	}
	StartSpan("range.rebuild").End("trims", len(oc.trims), "ads", oc.adsRemoved)
}
