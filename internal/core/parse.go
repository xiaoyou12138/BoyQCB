package core

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Parser m3u8 广告解析器（无内部可变状态竞争：由上层通过替换指针方式整体更新）
type Parser struct {
	Client     *http.Client
	UA         string
	Timeout    time.Duration
	Settings   *Settings
	Sites      []Site
	AdsLib     *AdsLib
	Cache      *Cache
	proxyCache sync.Map // host -> 生效代理地址字符串（空串=直连）
	lastProxy  sync.Map // host -> 最近一次实际使用的代理地址（供失败上报）
}

// NewParser 构造解析器
func NewParser(settings *Settings, sites []Site, adsLib *AdsLib, cacheDir string) *Parser {
	timeout := 30 * time.Second
	if settings != nil && settings.FetchTimeout > 0 {
		timeout = time.Duration(settings.FetchTimeout) * time.Second
	}
	ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64)"
	if settings != nil && settings.UserAgent != "" {
		ua = settings.UserAgent
	}
	cacheTTL := 7 * 24 * time.Hour
	if settings != nil && settings.CacheTTL > 0 {
		cacheTTL = time.Duration(settings.CacheTTL) * time.Second
	}
	p := &Parser{
		UA:       ua,
		Timeout:  timeout,
		Settings: settings,
		Sites:    sites,
		AdsLib:   adsLib,
		Cache: &Cache{
			Dir: cacheDir,
			TTL: cacheTTL,
		},
	}
	// 请求级动态选路：按目标 URL 命中的站点决定走哪个代理（站点级 > 全局 > 环境变量）
	p.Client = newHTTPClient(timeout, p.proxyFor)
	return p
}

// proxyFor 作为 Transport.Proxy 回调：按请求目标选择出网代理。
// 返回 nil,nil 表示直连（同时会覆盖 http_proxy 等环境变量）。
func (p *Parser) proxyFor(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	host := strings.ToLower(req.URL.Host)
	raw := ""
	if cached, ok := p.proxyCache.Load(host); ok {
		raw, _ = cached.(string)
	} else if s := p.FindSite(req.URL.String()); s != nil && strings.TrimSpace(s.ProxyURL) != "" {
		// 站点级代理固定不变，缓存复用，省去每次请求重新匹配站点
		raw = strings.TrimSpace(s.ProxyURL)
		p.proxyCache.Store(host, raw)
	} else if p.Settings != nil && p.Settings.ProxyPoolEnable {
		// 代理池按次取用（轮换/随机由池策略决定），不缓存；
		// 池暂时为空时也不写缓存，池刷新后下一次请求即可自动走代理，无需重建解析器
		raw = DefaultPool().Take()
	} else {
		p.proxyCache.Store(host, "")
	}
	// 直连时同样写入，避免上一次的残值被误判为本次实际使用的代理
	p.lastProxy.Store(host, raw)
	return ParseProxyURL(raw, req)
}

// LastProxy 返回最近一次为该 URL 分配的代理地址（代理池失败上报用），直连时为空串
func (p *Parser) LastProxy(u string) string {
	if p == nil || u == "" {
		return ""
	}
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	}
	if i := strings.IndexAny(u, "/?#"); i >= 0 {
		u = u[:i]
	}
	host := strings.ToLower(u)
	if i := strings.LastIndex(host, ":"); i > 0 && !strings.Contains(host[i+1:], "]") {
		host = host[:i]
	}
	if v, ok := p.lastProxy.Load(host); ok {
		s, _ := v.(string)
		return s
	}
	return ""
}

// ParseProxyURL 解析代理地址：空串跟随环境变量（无环境变量则直连）；
// "-"/"direct" 强制直连；缺 scheme 时默认按 http:// 处理。
func ParseProxyURL(raw string, req *http.Request) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if req != nil {
			return http.ProxyFromEnvironment(req)
		}
		return nil, nil
	}
	if raw == "-" || strings.EqualFold(raw, "direct") {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "" {
		if u, err = url.Parse("http://" + raw); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// CloneWithClient 复制解析器并替换 HTTP 客户端（用于按请求临时指定代理）。
// 新解析器共享配置 / 广告库 / 缓存，但不带原代理选路缓存。
func (p *Parser) CloneWithClient(c *http.Client) *Parser {
	if c == nil {
		return p
	}
	return &Parser{
		Client:   c,
		UA:       p.UA,
		Timeout:  p.Timeout,
		Settings: p.Settings,
		Sites:    p.Sites,
		AdsLib:   p.AdsLib,
		Cache:    p.Cache,
	}
}

// ResetProxyCache 配置变更后清空 host -> 代理 的缓存
func (p *Parser) ResetProxyCache() {
	p.proxyCache.Range(func(k, _ any) bool {
		p.proxyCache.Delete(k)
		return true
	})
}

// SetCacheTTL 由 settings 同步缓存 TTL
func (p *Parser) SetCacheTTL(ttlSeconds int) {
	if p.Cache != nil {
		p.Cache.TTL = time.Duration(ttlSeconds) * time.Second
	}
}

// SiteOrigin 站点类型（name 去掉括号部分，对应 PHP site_origin）
func SiteOrigin(s *Site) string {
	if s == nil || s.Name == "" {
		return ""
	}
	if i := strings.Index(s.Name, "("); i >= 0 {
		return strings.TrimSpace(s.Name[:i])
	}
	return s.Name
}

// FindSite 按 URL 主机前缀 / 正则匹配启用中的站点（对应 PHP find_site）
//
// 遍历顺序：按站点 sort 升序（sort<=0 视为无穷大排最后，同级保持 rules.json 数组顺序），
// 保证「界面上排得越靠前，越优先命中」，与后台站点列表的排序一致。
//
// 正则作用域：默认只对 host 匹配；仅当正则显式以 ^ 开头或包含 :// 时才对整条 URL 匹配。
// 原因：库里大量规则是 lzcdn\d*、play-cdn\d*、mtime\d* 这类无锚点短串（\d* 表示零个或多个数字，
// 等价于「含该字样即命中」），若对整条 URL 匹配，任意站点 URL 的路径/参数里出现该字样就会被
// 跨站误捕获。限定 host 后，一条 URL 只会落到它自己 host 所属的那条规则上。
func (p *Parser) FindSite(link string) *Site {
	u, err := url.Parse(link)
	if err != nil || u.Host == "" {
		return nil
	}
	host := strings.ToLower(u.Host)
	for _, s := range p.sortedSites() {
		if !s.Enabled {
			continue
		}
		// 匹配前缀支持多个：url_prefixes 数组 + 旧单值 url_prefix
		for _, pre := range s.PrefixList() {
			if strings.HasPrefix(host, pre) {
				return s
			}
		}
		// 匹配正则支持多个：url_regexes 数组 + 旧单值 url_regex
		for _, rg := range s.RegexList() {
			if re, rerr := compileSiteRegex(rg); rerr == nil && re.MatchString(siteRegexTarget(rg, host, link)) {
				return s
			}
		}
	}
	return nil
}

// sortedSites 返回按 sort 升序排列的站点指针（sort<=0 排最后；同级保持数组顺序）
func (p *Parser) sortedSites() []*Site {
	idx := make([]int, 0, len(p.Sites))
	for i := range p.Sites {
		if p.Sites[i].Enabled {
			idx = append(idx, i)
		}
	}
	sort.SliceStable(idx, func(a, b int) bool {
		sa, sb := p.Sites[idx[a]].Sort, p.Sites[idx[b]].Sort
		if sa <= 0 {
			sa = math.MaxInt
		}
		if sb <= 0 {
			sb = math.MaxInt
		}
		return sa < sb
	})
	out := make([]*Site, 0, len(idx))
	for _, i := range idx {
		out = append(out, &p.Sites[i])
	}
	return out
}

// siteRegexTarget 决定正则的作用域：默认只匹配 host；显式 ^ 锚点或含 :// 时才匹配整条 URL
func siteRegexTarget(rg, host, link string) string {
	if strings.HasPrefix(rg, "^") || strings.Contains(rg, "://") {
		return link
	}
	return host
}

// siteRegexCache 站点正则编译缓存：FindSite 在每个出站请求（含每个 TS 片段）都会被调用，
// 逐条 regexp.Compile 代价明显，这里做带上限的进程级缓存。
var siteRegexCache sync.Map // string -> *regexp.Regexp

func compileSiteRegex(rg string) (*regexp.Regexp, error) {
	if v, ok := siteRegexCache.Load(rg); ok {
		if re, ok := v.(*regexp.Regexp); ok {
			return re, nil
		}
	}
	re, err := regexp.Compile(rg)
	if err != nil {
		return nil, err
	}
	n := 0
	siteRegexCache.Range(func(_, _ any) bool { n++; return false })
	if n > 512 {
		siteRegexCache.Range(func(k, _ any) bool { siteRegexCache.Delete(k); return true })
	}
	siteRegexCache.Store(rg, re)
	return re, nil
}

// SiteByID 按 ID 查找站点（含禁用，供测试页使用）；siteID 为空则回退 FindSite
func (p *Parser) SiteByID(siteID, link string) *Site {
	if siteID != "" {
		for i := range p.Sites {
			if p.Sites[i].ID == siteID {
				return &p.Sites[i]
			}
		}
	}
	return p.FindSite(link)
}

type parseOutcome struct {
	pl            *Playlist
	segs          []Segment
	lines         []string
	hits          [][2]int
	trims         map[int]SegmentTrim
	rangeHits     []SegmentRange
	templateIDs   []string
	templateDrops []int
	cleanText     string
	adsRemoved    int
	scanPending   bool // 段内模板扫描已转入后台，本次先用旧整段结果快速返回
}

type parseOptions struct {
	syncScan  bool   // 同步做模板扫描（测试页预览/人工等待时使用）
	cacheBase string // 供后台扫描完成后重建净化缓存
}

// parse 执行核心解析（不写缓存）
func (p *Parser) parse(link string, site *Site) (*parseOutcome, error) {
	return p.parseWithOptions(link, site, parseOptions{})
}

func (p *Parser) parseWithOptions(link string, site *Site, opt parseOptions) (*parseOutcome, error) {
	stageAll := StartSpan("parse.total", "link", link)
	defer func() { stageAll.End() }()
	pl, err := ResolvePlaylistOpt(p.Client, link, p.UA, p.Timeout, site.EffIndexMode(), site.StreamPick, site.FixedSub)
	if err != nil {
		return nil, fmt.Errorf("解析失败")
	}
	// 直接复用 ResolvePlaylistOpt 读回的正文：pl.URL 是跟随重定向后的最终地址，
	// pl.Content 就是该地址这一次请求的完整正文，二者同源（single / 主索引+子索引 /
	// fixed 子路径 / 子索引抓取失败回退 四条分支都在 m3u8.go 里成对赋值）。
	// 原先再按 pl.URL 抓一遍属于纯重复往返：同一个 URL 再下载一次（片源 A 单次 144774B，
	// 实测 0.6–1.9s），解析、渲染与扫描键还会落在「另一次请求」的正文上。
	// 保守处理：Content 为空（将来 ResolvePlaylist 变体没填 / 源站返回 0 字节）时回退直抓，
	// 不会因为字段缺省而解析出空列表。
	plSpan := StartSpan("parse.playlist", "url", pl.URL)
	content := pl.Content
	if strings.TrimSpace(content) == "" {
		plSpan.Attr("fallback_fetch", true)
		content, err = Fetch(p.Client, pl.URL, p.UA, p.Timeout)
		if err != nil {
			plSpan.End("err", err.Error())
			return nil, fmt.Errorf("解析失败")
		}
	} else {
		plSpan.Attr("reused", true)
	}
	plSpan.End("bytes", len(content))
	segs, lines := ParseSegments(content)
	StartSpan("parse.segments", "segs", len(segs)).End()

	// 广告检测：结构型模式（sequence/blockcut/shortblock/slicebatch）跑主检测后，
	// 时长指纹与内容哈希作为补充判据参与合并；纯指纹/哈希模式沿用原有主流程。
	detSpan := StartSpan("parse.detectAds", "mode", site.EffDetectMode())
	hits := p.detectAds(segs, site, pl.Base)
	detSpan.End("hits", len(hits))

	// cueblock 段内定界（规则见 cue_selfsup.go）：
	//   - 站点配了段内视觉模板时以模板为准（模板能精确到帧，且可跨片复用），这里不猜；
	//   - 没有模板时用「跨插播位重复投放的素材」定位广告：只有被证明在两个插播位里
	//     重复出现的帧才会被删/裁，其余一律保留 → 结构上保证不会删掉正片；
	//   - 证据不足（拿不到段/解码失败）时整块原样保留，绝不退回「整块删除」。
	cueTrims := map[int]SegmentTrim{}
	var cueDrops []int
	cueMode := site.EffCueTrimMode()
	isCueBlock := strings.EqualFold(site.EffDetectMode(), "cueblock") && len(hits) > 0
	// off：站点明确关闭插播位处理 → 粗命中也不生效，原样保留（广告会留着）
	if isCueBlock && cueMode == "off" {
		hits = nil
	}
	// selfsup：段内自监督定界（默认）；block：保留粗定位的整块删除（快，但块内正片一起没）
	if isCueBlock && cueMode == "selfsup" && len(site.AdTemplates) == 0 {
		cSpan := StartSpan("cue.selfsup", "pods", len(hits))
		cueKey := cueTrimKey(link, content, site)
		rec := p.loadCueTrimRecord(site.CacheSubdir, cueKey)
		if rec == nil {
			rec = &CueTrimRecord{Version: CueSelfSupVersion, Link: link}
			res := p.refineCuePodsEx(segs, hits, pl.Base, site.CacheSubdir)
			plan := &CueTrimPlan{Version: CueSelfSupVersion, Trims: map[int]SegmentTrim{}, Completed: true}
			if res != nil {
				plan.Trims = res.Trims
				plan.Drops = res.Drops
				plan.Hits = res.Hits
				plan.Warnings = res.Warnings
				plan.AdFrac = res.AdFrac
				plan.Compared = res.Compared
			}
			rec.Plans = []*CueTrimPlan{plan}
			p.saveCueTrimRecord(site.CacheSubdir, cueKey, rec)
		} else {
			cSpan.Attr("cache_hit", true)
		}
		// 粗定位的整块命中一律丢弃：块里的正片与广告已由上面的定界精确区分。
		hits = nil
		for _, plan := range rec.Plans {
			if plan == nil || !plan.Completed {
				continue
			}
			for idx, tr := range plan.Trims {
				cueTrims[idx] = tr
			}
			for _, idx := range plan.Drops {
				cueDrops = append(cueDrops, idx)
				hits = append(hits, [2]int{idx, idx})
			}
		}
		hits = MergeHits(hits)
		cSpan.End("trims", len(cueTrims), "drops", len(cueDrops))
	}

	// 段内模板：先定位到精确的广告区间，再与整段检测结果合并。
	// 模板命中过的块优先采用段内结果，旧的整段粗命中（常见于按 13.1s 整段学习）
	// 会被丢弃，避免把同一段内的正片前缀/后缀一起删掉。
	trims := map[int]SegmentTrim{}
	var rangeHits []SegmentRange
	var templateIDs []string
	var templateDrops []int
	scanPending := false
	var rr *RangeDetectResult
	if len(site.AdTemplates) > 0 {
		scanKey := rangeScanKey(link, content, site)
		if rec, ok := p.loadRangeScan(site.CacheSubdir, scanKey); ok {
			StartSpan("range.scanCacheHit").End("trims", len(rec.Trims))
			rr = rec.toResult()
		} else if opt.syncScan {
			sc := StartSpan("range.scanSync", "segs", len(segs))
			// 先试一次「零下载预筛」：命中就当场给精确结果；不命中再决定要不要同步全扫。
			fastRR, fastHandled := p.detectRangeAdsFast(segs, site, pl.Base)
			switch {
			case fastHandled:
				rr = fastRR
				trims := 0
				if rr != nil {
					trims = len(rr.Trims)
				}
				sc.End("trims", trims, "mode", "prefilter")
				p.saveRangeScanResult(site.CacheSubdir, link, scanKey, rr)
			default:
				// 估算下载量：xgplay17 这类「2 个候选块 38MB」的片源，同步扫要一分钟，
				// 页面不该陪着转圈——直接转后台，页面先拿到「后台识别中」。
				est := p.estimateRangeScanBytes(segs, shortDiscBlocks(segs, rangeMaxBlockSec), pl.Base)
				if est > previewScanMaxBytes {
					sc.End("skip", "big_download", "est_bytes", est)
					StartSpan("range.enqueue").End("segs", len(segs), "reason", "big_download")
					p.enqueueRangeScan(link, site, pl.Base, opt.cacheBase, scanKey, segs)
					scanPending = true
					break
				}
				// 小规模才同步扫，并且仍受预算约束（超时给部分结果、其余转后台）。
				rr = p.detectRangeAdsBudget(segs, site, pl.Base, previewScanBudget)
				trims := 0
				if rr != nil {
					trims = len(rr.Trims)
				}
				incomplete := rr != nil && rr.Incomplete
				sc.End("trims", trims, "incomplete", incomplete, "est_bytes", est)
				if incomplete {
					StartSpan("range.enqueue").End("segs", len(segs), "reason", "budget")
					p.enqueueRangeScan(link, site, pl.Base, opt.cacheBase, scanKey, segs)
					scanPending = true
				} else {
					p.saveRangeScanResult(site.CacheSubdir, link, scanKey, rr)
				}
			}
		} else {
			// 大量短块先用重复内容 HEAD 预筛：若候选块真实命中模板，首次请求就能返回精确结果。
			// 没有可靠候选/未命中时仍走后台全量扫描，不让整片逐块解码堵住 /api/clean。
			fastSpan := StartSpan("range.scanFast", "segs", len(segs))
			fastRR, handled := (*RangeDetectResult)(nil), false
			// 后台已在扫同一个键时不再重复跑同步预筛（否则每次请求都白等 ~1s）。
			if !rangeScanPending(scanKey) {
				fastRR, handled = p.detectRangeAdsFast(segs, site, pl.Base)
			} else {
				fastSpan.Attr("skipped_pending", true)
			}
			if handled {
				rr = fastRR
				trimCount := 0
				if rr != nil {
					trimCount = len(rr.Trims)
				}
				fastSpan.End("handled", true, "trims", trimCount)
				p.saveRangeScanResult(site.CacheSubdir, link, scanKey, rr)
			} else {
				fastSpan.End("handled", false)
				// 不在同步请求里下载/解码整块 TS：先用旧整段结果快速返回，后台扫描完成后再升级缓存。
				StartSpan("range.enqueue").End("segs", len(segs))
				p.enqueueRangeScan(link, site, pl.Base, opt.cacheBase, scanKey, segs)
				scanPending = true
			}
		}
	}
	if rr != nil {
		trims = rr.Trims
		if trims == nil {
			trims = map[int]SegmentTrim{}
		}
		rangeHits = rr.RangeHits
		templateIDs = rr.TemplateIDs
		templateDrops = append(templateDrops, rr.Drops...)
		templateDrops = append(templateDrops, rr.FallbackDrops...)
		templateDrops = uniqueInts(templateDrops)
		if len(rr.BlockSegments) > 0 || len(templateDrops) > 0 {
			affected := map[int]bool{}
			for _, idx := range rr.BlockSegments {
				affected[idx] = true
			}
			for _, idx := range templateDrops {
				affected[idx] = true
			}
			keptHits := make([][2]int, 0, len(hits))
			for _, h := range hits {
				overlap := false
				for idx := h[0]; idx <= h[1]; idx++ {
					if affected[idx] {
						overlap = true
						break
					}
				}
				if !overlap {
					keptHits = append(keptHits, h)
				}
			}
			hits = keptHits
		}
		for _, idx := range templateDrops {
			// 已在模板里得到精确区间的段不能再被整段删除。
			if _, ok := trims[idx]; ok {
				continue
			}
			hits = append(hits, [2]int{idx, idx})
		}
		hits = MergeHits(hits)
		sort.Slice(rangeHits, func(i, j int) bool {
			if rangeHits[i].Index != rangeHits[j].Index {
				return rangeHits[i].Index < rangeHits[j].Index
			}
			return rangeHits[i].Start < rangeHits[j].Start
		})
	}
	// cueblock 的段内裁剪并入最终裁剪表（与模板命中互不重叠：cueblock 站点没有模板）。
	if len(cueTrims) > 0 {
		if trims == nil {
			trims = map[int]SegmentTrim{}
		}
		for idx, tr := range cueTrims {
			trims[idx] = tr
		}
	}

	cleanText, adsRemoved := RenderCleanM3U8(lines, segs, hits, trims, pl.Base, "")
	StartSpan("parse.render").End("removed", adsRemoved, "trims", len(trims))
	return &parseOutcome{
		pl: pl, segs: segs, lines: lines, hits: hits, trims: trims, rangeHits: rangeHits,
		templateIDs: templateIDs, templateDrops: templateDrops, cleanText: cleanText, adsRemoved: adsRemoved,
		scanPending: scanPending,
	}, nil
}

// 结构型检测方式：这些模式原先只跑结构判据，站点配置的时长指纹被完全忽略，
// 导致「测试页标记学习写入的指纹不生效」。现统一在结构检测后补跑指纹/哈希。
func isStructuralMode(mode string) bool {
	switch mode {
	case "auto", "sequence", "blockcut", "shortblock", "slicebatch", "discpair", "cueblock":
		return true
	}
	return false
}

// tolerance 返回时长匹配容差（未配置时取 0.05）
func (p *Parser) tolerance() float64 {
	if p.Settings != nil && p.Settings.MatchTolerance > 0 {
		return p.Settings.MatchTolerance
	}
	return 0.05
}

// detectAds 广告检测总入口：按站点 detect_mode 选择主判据，再补齐指纹/哈希与保护指纹
func (p *Parser) detectAds(segs []Segment, site *Site, base string) [][2]int {
	mode := strings.ToLower(strings.TrimSpace(site.EffDetectMode()))
	var hits [][2]int
	switch mode {
	case "auto", "sequence":
		// auto：自动（直链站点未配置检测方式时的默认）—— 以 sequence 为主判据，
		// 结构检测后由 finishDetect 补跑时长指纹/内容哈希，避免漏判
		// 判据：广告插播的 TS 与正片不连贯（路径/域名不同 或 序号断裂）
		hits = FindAdsBySequence(segs)
	case "blockcut":
		// 判据：广告块尾片被截断（短于众数时长），块整体被 DISCONTINUITY 包裹
		hits = FindAdsByBlockCut(segs)
	case "shortblock":
		// 判据：整片 DISCONTINUITY 很少、正片块极长，广告是孤立的短块（≤30片/60s）
		hits = FindAdsByShortBlock(segs)
	case "slicebatch":
		// 判据：广告与正片属于两次切片任务，文件 mtime（ETag 前缀/Last-Modified）批次不同
		// 信号不可用时回退 blockcut（尾片截断），避免开了新模式反而漏判既有样本
		hits = FindAdsBySliceBatch(p.Client, segs, base, p.UA, p.Timeout)
		if len(hits) == 0 {
			hits = FindAdsByBlockCut(segs)
		}
	case "discpair":
		// 判据：连续双 DISCONTINUITY 入口 + 块内存在非众数时长（见 discpair.go）
		// 适用：正片均匀切片且分卷频繁插单 DISC 的源站，广告块统一双 DISC 包裹、
		// 块内时长偏离众数；正片分卷虽也双 DISC 但全众数时长，不会被误删
		hits = FindAdsByDiscPair(segs)
	case "cueblock":
		// 判据：广告固定插在若干 cue 时点（约 10/30 分钟），插播段自成短 DISCONTINUITY 块
		// （见 cueblock.go）。只看时长 + DISCONTINUITY，不下载、不解码、不依赖 ffmpeg，
		// 用于「广告起止秒逐片漂移、时长指纹/段内模板都学不住」的源站（svip.xgplay 系列）
		hits = FindAdsByCueBlock(segs, site.CueSeconds, site.CueWindow, site.CueMaxBlockSec, site.CueMaxBlockSegs)
	default:
		// 未显式配置 / fingerprint / hash / both：指纹 + 哈希主流程（保持既有行为）
		return p.finishDetect(segs, site, p.detectByFingerprintAndHash(segs, site, base, mode), base, mode)
	}
	return p.finishDetect(segs, site, hits, base, mode)
}

// finishDetect 收尾：先用保护指纹撤销误判区间，再（结构模式下）并入指纹/哈希的补充命中
func (p *Parser) finishDetect(segs []Segment, site *Site, hits [][2]int, base, mode string) [][2]int {
	tol := p.tolerance()

	// 1) 保护指纹优先：命中正片指纹的区间一律撤销，修正「正片被误判为广告」
	hits = ApplyKeepProtect(segs, site, hits, tol)

	// 2) 结构模式下补跑时长指纹：站点规则里配了指纹就应当参与剔除（修复指纹长期失效）
	if isStructuralMode(mode) {
		fpHits := p.detectByFingerprintOnly(segs, site, base)
		if len(fpHits) > 0 {
			fpHits = ApplyKeepProtect(segs, site, fpHits, tol)
			hits = unionHits(hits, fpHits, len(segs))
		}
	}
	return hits
}

// detectByFingerprintOnly 仅按时长指纹检测（结构模式的补充判据），可选哈希确认。
// 使用带广告边界确认的匹配：正片时长与指纹同构（如正片大量 4.0s 段）时，
// 普通滑动匹配会把成片正片误删，边界确认只保留确实处于插播边界（片头/片尾/DISCONTINUITY/时长突变）的命中。
func (p *Parser) detectByFingerprintOnly(segs []Segment, site *Site, base string) [][2]int {
	fps := site.AdsFPList()
	if len(fps) == 0 {
		return nil
	}
	hits := FindAdsMultiBoundary(segs, fps, p.tolerance())
	if len(hits) == 0 {
		return nil
	}
	if p.Settings != nil && p.Settings.UseHashCheck {
		if confirmed, ok := p.confirmByHash(segs, site, base, hits); ok {
			hits = confirmed
		}
	}
	return hits
}

// detectByFingerprintAndHash 纯指纹 / 哈希模式的主流程（原 parse 内 else 分支，行为不变）
func (p *Parser) detectByFingerprintAndHash(segs []Segment, site *Site, base, mode string) [][2]int {
	hits := [][2]int{}

	// 时长指纹匹配
	useDur := mode == "fingerprint" || mode == "both" ||
		site.ParseType == "" || site.ParseType == "duration" || site.ParseType == "both"
	if useDur {
		if fps := site.AdsFPList(); len(fps) > 0 {
			// 走「带边界确认」的匹配：只在广告块边界（时长突变 / 流末尾）或指纹与正片不同构时
			// 才接受命中。旧的无条件滑动会把同长度的正片段全部删掉（52234 案例：单段指纹 [4.67]
			// 命中 7 段，其中 6 段是正片）。
			hits = FindAdsMultiBoundary(segs, fps, p.tolerance())
		}
	}

	// 内容 SHA256 校验：确认时长命中 + 抓改时长的漏网之鱼（对应 PHP api.php 主流程，带生态兼容兜底）
	useHash := p.Settings != nil && p.Settings.UseHashCheck &&
		(mode == "hash" || mode == "both" || site.ParseType == "" || site.ParseType == "hash" || site.ParseType == "both")
	if useHash {
		if confirmed, ok := p.confirmByHash(segs, site, base, hits); ok {
			hits = confirmed
		}
	}
	return hits
}

// confirmByHash 用内容哈希库校验候选区间；返回 (确认后的区间, 是否采纳)
//
// 采纳规则（按候选来源区分，修复「人工标记学习写入的指纹被哈希否决」）：
//   - 时长指纹命中（hits）：来自站点规则，含测试页标记学习写入的广告素材。
//     「哈希库未收录该素材」不等于「不是广告」，若让哈希否决，新学习的广告将永远删不掉，
//     因此指纹命中一律保留，哈希只做补充确认、不做否决依据。
//   - 结构候选（CandidateByStructure）：纯靠时长结构猜测、无指纹背书，必须经内容哈希确认才采纳，
//     避免仅凭时长巧合误删正片。
//   - 两类都为空时沿用原命中（兜底）。
func (p *Parser) confirmByHash(segs []Segment, site *Site, base string, hits [][2]int) ([][2]int, bool) {
	sampleSize, groups := HashGroupsForSite(site, p.AdsLib)
	if len(groups) == 0 {
		return hits, false
	}
	// 1) 时长指纹命中：直接保留（哈希库未收录不该成为否决理由）
	seen := make(map[[2]int]bool, len(hits)+15)
	confirmed := make([][2]int, 0, len(hits)+8)
	for _, h := range hits {
		if seen[h] {
			continue
		}
		seen[h] = true
		confirmed = append(confirmed, h)
	}
	// 2) 结构候选：无指纹背书，并发采样做内容哈希确认
	// maxCand=8：候选每个至少产生一次采样请求，源站单请求延迟约 1s，候选越多冷启动越慢
	structCands := make([][2]int, 0, 8)
	for _, c := range CandidateByStructure(segs, groups, 8) {
		if !seen[c] {
			seen[c] = true
			structCands = append(structCands, c)
		}
	}
	if len(structCands) > 0 {
		okFlags := verifyCandidates(p.Client, segs, structCands, base, p.UA, sampleSize, groups, p.Timeout)
		for i, ok := range okFlags {
			if ok {
				confirmed = append(confirmed, structCands[i])
			}
		}
	}
	sort.Slice(confirmed, func(i, j int) bool { return confirmed[i][0] < confirmed[j][0] })
	confirmed = mergeSpans(confirmed)
	if len(confirmed) == 0 {
		// 兼容兜底：全部命中被哈希否决时，说明哈希库不含当前站点广告（如新增自定义站点），
		// 回退到纯指纹命中继续剔除，避免"新站永远删不掉广告"
		return hits, false
	}
	return confirmed, true
}

// unionHits 把补充命中并入主命中：合并后广告总段数超过总段数 30% 时放弃补充（宁可不删，不可错删）
func unionHits(main, extra [][2]int, totalSegs int) [][2]int {
	if len(extra) == 0 {
		return main
	}
	if len(main) == 0 {
		if hitSegCount(extra)*10 > totalSegs*3 {
			return main
		}
		return extra
	}
	merged := MergeHits(append(append([][2]int{}, main...), extra...))
	if hitSegCount(merged)*10 > totalSegs*3 {
		return main // 补充后剔除量过大，判为不可信，保持原样
	}
	return merged
}

// hitSegCount 统计命中区间覆盖的片段总数
func hitSegCount(hits [][2]int) int {
	n := 0
	for _, h := range hits {
		if h[1] >= h[0] {
			n += h[1] - h[0] + 1
		}
	}
	return n
}

// mergeSpans 排序后合并重叠 / 相邻的片段区间（1-based，闭区间）
func mergeSpans(spans [][2]int) [][2]int {
	if len(spans) == 0 {
		return spans
	}
	out := [][2]int{spans[0]}
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		if s[0] <= last[1]+1 {
			if s[1] > last[1] {
				last[1] = s[1]
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

// newHTTPClient 构造高并发友好的 HTTP 客户端：
// 默认 Transport 的 MaxIdleConnsPerHost 仅为 2，并发采样时会反复重建 TLS 连接，
// 是接口慢的隐藏因素；这里放宽连接池并缩短握手超时。
func newHTTPClient(timeout time.Duration, proxyFn func(*http.Request) (*url.URL, error)) *http.Client {
	if proxyFn == nil {
		proxyFn = http.ProxyFromEnvironment
	}
	tr := &http.Transport{
		Proxy: proxyFn,
		DialContext: (&net.Dialer{
			Timeout:   8 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   32,
		MaxConnsPerHost:       64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

// resTime 生成响应的 Time 字段：{秒,两位小数} + 日期时间 + 星期
func resTime(start time.Time) string {
	return fmt.Sprintf("%.2fs %s", time.Since(start).Seconds(), TimeTok(start))
}

// ParseDetail 解析过程详情（供统计/记录使用）
type ParseDetail struct {
	Site      *Site
	Hits      [][2]int
	CleanText string
	TotalSegs int
	KeptSegs  int
	AdsSegs   int
	FromCache bool
	SubURL    string
	BaseURL   string
}

// Clean 对外主接口：url -> 净化后缓存地址（对应 PHP api.php 主流程）
func (p *Parser) Clean(link, cacheBase string) (*Res, *ParseDetail) {
	start := time.Now()

	site := p.FindSite(link)
	if site == nil {
		return &Res{Code: 404, Msg: "非本站资源"}, nil
	}

	key := CacheKeyForSite(link, site)
	subdir := site.CacheSubdir
	cacheURL := p.Cache.URL(subdir, key, cacheBase)

	// 写入净化列表：段内裁剪的 TS 由 /api/clean/ts 按需生成并缓存。
	writeOutcome := func(oc *parseOutcome) error {
		return p.writeCleanOutcome(oc, site, link, cacheBase, key, subdir)
	}

	// 直链播放（parse_type=direct）：解析并检测广告，但命中 0 段广告时直接回源站地址，
	// 不读不写本地缓存——没有插播广告的片源无需再造一份净化副本
	if site.IsDirect() {
		oc, err := p.parseWithOptions(link, site, parseOptions{cacheBase: cacheBase})
		if err != nil {
			return &Res{Code: 404, Msg: err.Error()}, nil
		}
		if oc.adsRemoved == 0 && len(oc.trims) == 0 {
			src := strings.TrimSpace(oc.pl.URL)
			if src == "" {
				src = link
			}
			return &Res{Code: 200, Msg: "解析成功（直链源址）", Origin: SiteOrigin(site), Link: link, URL: src, Time: resTime(start)},
				&ParseDetail{Site: site, Hits: nil, CleanText: oc.cleanText,
					TotalSegs: len(oc.segs), KeptSegs: len(oc.segs), AdsSegs: 0,
					SubURL: oc.pl.URL, BaseURL: oc.pl.Base}
		}
		// 有广告：与常规流程一致，落净化缓存后返回本地地址
		if err := writeOutcome(oc); err != nil {
			return &Res{Code: 500, Msg: err.Error()}, nil
		}
		return &Res{Code: 200, Msg: "解析成功", Origin: SiteOrigin(site), Link: link, URL: cacheURL, Time: resTime(start)},
			&ParseDetail{Site: site, Hits: oc.hits, CleanText: oc.cleanText,
				TotalSegs: len(oc.segs), KeptSegs: len(oc.segs) - oc.adsRemoved, AdsSegs: oc.adsRemoved,
				SubURL: oc.pl.URL, BaseURL: oc.pl.Base}
	}

	// 命中有效缓存
	if ok, mt := p.Cache.Hit(subdir, key); ok && time.Since(mt) < p.Cache.TTL {
		// 有模板的站点：命中缓存时仍可能是一份「异步扫描前」的旧列表（里面广告还在）。
		// 这里不阻塞请求，只在后台确认「这个链接到底有没有扫描记录」，没有就重算一次并原子覆盖。
		if len(site.AdTemplates) > 0 {
			p.refreshStaleCleanAsync(link, cacheBase, site, key, subdir)
		}
		return &Res{Code: 200, Msg: "解析成功", Origin: SiteOrigin(site), Link: link, URL: cacheURL, Time: resTime(start)},
			&ParseDetail{Site: site, FromCache: true}
	}

	oc, err := p.parseWithOptions(link, site, parseOptions{cacheBase: cacheBase})
	if err != nil {
		return &Res{Code: 404, Msg: err.Error()}, nil
	}

	// 原子落盘缓存
	if err := writeOutcome(oc); err != nil {
		return &Res{Code: 500, Msg: err.Error()}, nil
	}

	msg := "解析成功"
	if oc.scanPending {
		msg = "解析成功（段内广告后台识别中，稍后刷新即为精确版）"
	}
	return &Res{Code: 200, Msg: msg, Origin: SiteOrigin(site), Link: link, URL: cacheURL, Time: resTime(start)},
		&ParseDetail{Site: site, Hits: oc.hits, CleanText: oc.cleanText,
			TotalSegs: len(oc.segs), KeptSegs: len(oc.segs) - oc.adsRemoved, AdsSegs: oc.adsRemoved,
			SubURL: oc.pl.URL, BaseURL: oc.pl.Base}
}

// writeCleanOutcome 把一次解析结果落成净化列表（必要时先写裁剪计划 sidecar）。
// 计划必须先于 m3u8 落盘，否则客户端可能拿到没有裁剪规则的列表。
func (p *Parser) writeCleanOutcome(oc *parseOutcome, site *Site, link, cacheBase, key, subdir string) error {
	if oc == nil {
		return fmt.Errorf("解析结果为空")
	}
	if len(oc.trims) > 0 {
		keyBase := strings.TrimSuffix(key, ".m3u8")
		rootBase := strings.TrimSuffix(cacheBase, "/cache")
		prefix := rootBase + "/api/clean/ts?sub=" + url.QueryEscape(subdir) + "&k=" + url.QueryEscape(keyBase) + "&i="
		oc.cleanText, _ = RenderCleanM3U8(oc.lines, oc.segs, oc.hits, oc.trims, oc.pl.Base, prefix)
		plan := &CleanPlan{
			Version: RangeCleanVersion, SiteID: site.ID, Link: link, SubURL: oc.pl.URL, CacheSubdir: subdir,
			Trims: oc.trims, Drops: oc.templateDrops, RangeHits: oc.rangeHits, TemplateIDs: oc.templateIDs,
		}
		if err := p.Cache.WriteCleanPlan(subdir, key, plan); err != nil {
			return fmt.Errorf("写入段内裁剪计划失败")
		}
	}
	return p.Cache.Write(subdir, key, oc.cleanText)
}

var (
	staleRefreshMu  sync.Mutex
	staleRefreshing = map[string]bool{}
)

// refreshStaleCleanAsync 在后台确认「这份净化缓存对应的链接有没有扫描记录」：
// 没有（说明它是异步扫描之前写出的旧列表，段内广告还没去掉）就重算一次并原子覆盖。
// 每个缓存键同时只允许一个后台刷新，避免并发请求打出多个重复解析。
func (p *Parser) refreshStaleCleanAsync(link, cacheBase string, site *Site, key, subdir string) {
	if p == nil || site == nil || p.Cache == nil {
		return
	}
	guard := subdir + "/" + key
	staleRefreshMu.Lock()
	if staleRefreshing[guard] {
		staleRefreshMu.Unlock()
		return
	}
	staleRefreshing[guard] = true
	staleRefreshMu.Unlock()
	go func() {
		defer func() {
			staleRefreshMu.Lock()
			delete(staleRefreshing, guard)
			staleRefreshMu.Unlock()
		}()
		if p.hasRangeScanForLink(subdir, link) {
			return
		}
		sp := StartSpan("range.staleRefresh", "subdir", subdir)
		oc, err := p.parseWithOptions(link, site, parseOptions{cacheBase: cacheBase})
		if err != nil {
			sp.End("err", err.Error())
			return
		}
		if err := p.writeCleanOutcome(oc, site, link, cacheBase, key, subdir); err != nil {
			sp.End("err", err.Error())
			return
		}
		sp.End("pending", oc.scanPending)
	}()
}

// PreviewResult M3U8 测试页返回结构
type PreviewResult struct {
	SiteName    string         `json:"site_name"`
	SiteID      string         `json:"site_id"`
	OriginText  string         `json:"origin_text"`
	CleanText   string         `json:"clean_text"`
	TotalSegs   int            `json:"total_segs"`
	AdsSegs     int            `json:"ads_segs"`
	KeptSegs    int            `json:"kept_segs"`
	TrimmedSegs int            `json:"trimmed_segs,omitempty"` // 段内裁剪保留（不是整段删除）的段数
	Hits        [][2]int       `json:"hits"`                   // 广告区间，1-based 段号闭区间
	AdRanges    []SegmentRange `json:"ad_ranges,omitempty"`    // 模板给出的精确段内广告区间
	Segments    []SegmentView  `json:"segments"`               // 片段明细（含补全后的绝对地址）
	SubURL      string         `json:"sub_url"`
	BaseURL     string         `json:"base_url"`
	ElapsedMs   int64          `json:"elapsed_ms"`
	CleanedAt   string         `json:"cleaned_at"`
	Proxy       string         `json:"proxy"`      // 本次解析出网实际使用的代理（站点级/代理池），直连为空
	Direct      bool           `json:"direct"`     // 站点是否为直链播放（parse_type=direct）
	DirectURL   string         `json:"direct_url"` // 直链站点且未检测到广告时对外输出的源站地址（否则为空）
	Token       string         `json:"token"`      // 播放预览凭证（web 层生成）
	Ok          bool           `json:"ok"`
	Msg         string         `json:"msg"`
	Plan        *CleanPlan     `json:"-"` // 仅服务端预览播放使用，不把裁剪计划暴露给客户端
}

// Preview 供后台 M3U8 测试页使用：不查询/不写缓存，直接解析对比
func (p *Parser) Preview(link, siteID string) *PreviewResult {
	start := time.Now()
	res := &PreviewResult{Ok: false}

	if !isHTTPLink(strings.TrimSpace(link)) {
		res.Msg = "地址必须为 http(s) 链接"
		res.ElapsedMs = time.Since(start).Milliseconds()
		return res
	}
	site := p.SiteByID(siteID, link)
	if site == nil {
		res.Msg = "非本站资源或未匹配到站点规则"
		res.ElapsedMs = time.Since(start).Milliseconds()
		return res
	}

	oc, err := p.parseWithOptions(link, site, parseOptions{syncScan: true})
	if err != nil {
		res.Msg = err.Error()
		res.ElapsedMs = time.Since(start).Milliseconds()
		return res
	}

	res.SiteName = site.Name
	res.SiteID = site.ID
	res.OriginText = oc.pl.Content
	res.CleanText = oc.cleanText
	res.TotalSegs = len(oc.segs)
	res.AdsSegs = oc.adsRemoved
	res.KeptSegs = len(oc.segs) - oc.adsRemoved
	res.TrimmedSegs = len(oc.trims)
	res.Hits = oc.hits
	res.AdRanges = oc.rangeHits
	res.Plan = &CleanPlan{
		Version: RangeCleanVersion, SiteID: site.ID, Link: link, SubURL: oc.pl.URL, CacheSubdir: site.CacheSubdir,
		Trims: oc.trims, Drops: oc.templateDrops, RangeHits: oc.rangeHits, TemplateIDs: oc.templateIDs,
	}
	res.Segments = buildSegmentViews(oc.segs, oc.hits, oc.pl.Base, oc.rangeHits, oc.trims)
	res.SubURL = oc.pl.URL
	res.BaseURL = oc.pl.Base
	res.ElapsedMs = time.Since(start).Milliseconds()
	res.CleanedAt = TimeTok(time.Now())
	res.Proxy = p.LastProxy(link)
	res.Direct = site.IsDirect()
	if res.Direct && res.AdsSegs == 0 && res.TrimmedSegs == 0 {
		res.DirectURL = oc.pl.URL
	}
	res.Ok = true
	return res
}

// buildSegmentViews 生成片段明细：相对地址补全为可直链访问的绝对地址，并标注广告命中与起始时间
func buildSegmentViews(segs []Segment, hits [][2]int, base string, rangeHits []SegmentRange, trims map[int]SegmentTrim) []SegmentView {
	adMap := make(map[int]bool, len(hits)*2)
	for _, h := range hits {
		for i := h[0]; i <= h[1]; i++ {
			adMap[i] = true
		}
	}
	rangeMap := map[int][]TimeRange{}
	for _, r := range rangeHits {
		rangeMap[r.Index] = append(rangeMap[r.Index], TimeRange{Start: r.Start, End: r.End})
	}
	out := make([]SegmentView, 0, len(segs))
	start := 0.0
	for _, sg := range segs {
		u := sg.Name
		if !httpRe.MatchString(strings.TrimSpace(u)) {
			u = AbsFromDir(base, strings.TrimSpace(u))
		}
		_, trimmed := trims[sg.Idx]
		out = append(out, SegmentView{
			Index:    sg.Idx,
			Dur:      sg.Dur,
			URI:      sg.Name,
			URL:      u,
			Ad:       adMap[sg.Idx],
			Start:    start,
			AdRanges: rangeMap[sg.Idx],
			Trimmed:  trimmed,
		})
		start += sg.Dur
	}
	return out
}
