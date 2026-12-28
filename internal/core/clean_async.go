package core

import (
	"strings"
	"sync"
	"time"
)

// 异步准备（优化 /api/clean 响应速度）：
//
// cueblock 自监督段内定界在冷请求时需要下载并解码插播位片段（本机实测 1–2.5s，
// 网络差时更久），而 /api/clean 的调用方只想要一个「净化后的 m3u8 地址」。
// 因此冷请求立即返回缓存地址，真正的解析+落盘放到后台；播放器请求该 m3u8 时，
// web 层通过 WaitCleanPrep 等待就绪（文件一落盘立刻返回）。
// 同一缓存键同时只准备一次；命中已有缓存时仍走同步快速返回（0 成本）。
var (
	cleanPrepMu      sync.Mutex
	cleanPrepPending = map[string]chan struct{}{}
)

// cleanPrepRel 是「相对 cache 目录的 m3u8 路径」（正斜杠），与 /cache/ 请求的 rel 一致。
func cleanPrepRel(subdir, key string) string {
	s := strings.Trim(strings.ReplaceAll(subdir, "\\", "/"), "/")
	if s == "" {
		return strings.TrimSuffix(key, ".m3u8") + ".m3u8"
	}
	return s + "/" + strings.TrimSuffix(key, ".m3u8") + ".m3u8"
}

// CleanFast 对外解析入口（/api/clean）：
//   - 命中有效缓存：直接返回（0 外网请求）；
//   - cueblock+selfsup 且无模板站点的冷请求：立即返回净化缓存地址，后台准备；
//   - 其他情况：走原来的同步 Clean。
func (p *Parser) CleanFast(link, cacheBase string) (*Res, *ParseDetail) {
	start := time.Now()
	site := p.FindSite(link)
	if site == nil {
		return &Res{Code: 404, Msg: "非本站资源"}, nil
	}
	if site.IsDirect() {
		return p.Clean(link, cacheBase)
	}
	slow := strings.EqualFold(site.EffDetectMode(), "cueblock") &&
		site.EffCueTrimMode() == "selfsup" && len(site.AdTemplates) == 0
	if !slow {
		return p.Clean(link, cacheBase)
	}
	key := CacheKeyForSite(link, site)
	subdir := site.CacheSubdir
	cacheURL := p.Cache.URL(subdir, key, cacheBase)
	if ok, mt := p.Cache.Hit(subdir, key); ok && time.Since(mt) < p.Cache.TTL {
		return &Res{Code: 200, Msg: "解析成功", Origin: SiteOrigin(site), Link: link, URL: cacheURL, Time: resTime(start)},
			&ParseDetail{Site: site, FromCache: true}
	}
	p.startCleanPrep(link, cacheBase, site, key, subdir)
	return &Res{Code: 200, Msg: "解析成功", Origin: SiteOrigin(site), Link: link, URL: cacheURL, Time: resTime(start)},
		&ParseDetail{Site: site}
}

// startCleanPrep 启动后台准备（同一 rel 同时只跑一个）。
func (p *Parser) startCleanPrep(link, cacheBase string, site *Site, key, subdir string) {
	rel := cleanPrepRel(subdir, key)
	cleanPrepMu.Lock()
	if _, ok := cleanPrepPending[rel]; ok {
		cleanPrepMu.Unlock()
		return
	}
	ch := make(chan struct{})
	cleanPrepPending[rel] = ch
	cleanPrepMu.Unlock()
	go func() {
		defer func() {
			cleanPrepMu.Lock()
			delete(cleanPrepPending, rel)
			cleanPrepMu.Unlock()
			close(ch)
		}()
		oc, err := p.parseWithOptions(link, site, parseOptions{cacheBase: cacheBase})
		if err != nil {
			return
		}
		_ = p.writeCleanOutcome(oc, site, link, cacheBase, key, subdir)
	}()
}

// WaitCleanPrep 等待某份 m3u8 缓存的后台准备完成；没有在准备中则立即返回。
// timeout 防止源站长时间不可达时播放器请求无限挂起。
func WaitCleanPrep(rel string, timeout time.Duration) {
	cleanPrepMu.Lock()
	ch := cleanPrepPending[rel]
	cleanPrepMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case <-ch:
	case <-time.After(timeout):
	}
}
