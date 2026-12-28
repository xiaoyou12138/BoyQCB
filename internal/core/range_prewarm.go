package core

// S5：扫描命中后，在后台把「首个会被播放的裁剪段」预先物化掉。
//
// 改后首播冷路径 2091ms 里 encode 占 1877–1948ms（S4 实测），而扫描（S1–S3 之后）
// 已经在后台把 trims 算出来了 —— 从「扫描写完记录」到「播放器请求第一个裁剪段」
// 之间的这段空窗完全可以用来编码。于是：扫描写回记录后，把**段序最小**的那个 trim
// 塞进后台队列物化；播放器第一次请求 /api/clean/ts 时就是 stat+open（≈0ms）。
//
// 为什么要小心（S5 的坑都在这里）：
//  1. TrimCachePath 的键是 md5(TrimEncoderVersion|SourceURL|StartFrame|EndFrame|FPS)，
//     **不含编码参数与线程数**。所以后台物化必须走与前台完全相同的 MaterializeSegmentTrim，
//     一个字节都不能变（不允许在这里加 -threads 或任何滤镜），否则同一键会存下不同字节
//     的产物，命中时连帧数校验都不会跑。
//  2. 编码是 CPU 密集型（单段 0.4–1.5s）。所以：单 worker、且**只在扫描空闲时**才抢
//     S3 的进程级名额（rangeScanUnitSem，容量 4）；抢不到就放弃本轮（下次播放退回
//     改前的同步物化，行为不退化）。
//  3. 只做 1 段：段序最小 = 净化列表里第一个由本服务提供的裁剪段。用户从中间 seek
//     起播时首个请求可能是别的段，那种情况仍走同步物化（见 s5‑trim-prewarm.md §假设）。

import (
	"os"
	"sync"
	"time"
)

const (
	// prewarmMaxWait 扫描一直忙就放弃预热；播放时退回同步物化（行为同 S4 之前）。
	prewarmMaxWait = 45 * time.Second
	// prewarmPoll 等「扫描空闲」的轮询间隔（best-effort 后台任务，50ms 足够）。
	prewarmPoll = 50 * time.Millisecond
)

type prewarmJob struct {
	p      *Parser
	trim   SegmentTrim
	subdir string
}

var (
	prewarmOnce sync.Once
	prewarmCh   = make(chan prewarmJob, 8)
	prewarmMu   sync.Mutex
	prewarmSeen = map[string]bool{} // 按产物路径去重：同一区间只排一次
)

// firstTrim 返回段序最小的裁剪段 —— 净化列表按段序输出，播放器从头起播时
// 第一个由本服务提供的裁剪段就是它。
func firstTrim(trims map[int]SegmentTrim) (SegmentTrim, bool) {
	var best SegmentTrim
	found := false
	for _, t := range trims {
		if t.EndFrame <= t.StartFrame || t.SourceURL == "" || t.FPS <= 0 {
			continue
		}
		if !found || t.Index < best.Index {
			best, found = t, true
		}
	}
	return best, found
}

// enqueueTrimPrewarm 把「首个裁剪段」放进后台预热队列（已物化/排队中则跳过，队列满则丢弃）。
func (p *Parser) enqueueTrimPrewarm(subdir string, trims map[int]SegmentTrim) {
	if p == nil || p.Cache == nil || len(trims) == 0 {
		return
	}
	trim, ok := firstTrim(trims)
	if !ok {
		return
	}
	outPath := TrimCachePath(p.Cache.Dir, subdir, trim)
	if st, err := os.Stat(outPath); err == nil && st.Size() > 0 {
		return
	}
	prewarmMu.Lock()
	if prewarmSeen[outPath] {
		prewarmMu.Unlock()
		return
	}
	prewarmSeen[outPath] = true
	prewarmMu.Unlock()

	prewarmOnce.Do(func() { go prewarmWorker() })
	select {
	case prewarmCh <- prewarmJob{p: p, trim: trim, subdir: subdir}:
	default:
		prewarmMu.Lock()
		delete(prewarmSeen, outPath)
		prewarmMu.Unlock()
	}
}

func prewarmWorker() {
	for job := range prewarmCh {
		job.run()
	}
}

func (j prewarmJob) run() {
	outPath := TrimCachePath(j.p.Cache.Dir, j.subdir, j.trim)
	defer func() {
		prewarmMu.Lock()
		delete(prewarmSeen, outPath)
		prewarmMu.Unlock()
	}()
	span := StartSpan("trim.prewarm", "seg", j.trim.Index, "from", j.trim.StartFrame, "to", j.trim.EndFrame,
		"frames", j.trim.EndFrame-j.trim.StartFrame)
	waitFrom := time.Now()
	if !acquireScanIdle(prewarmMaxWait) {
		span.End("skip", "scan_busy", "wait_ms", msSinceMs(waitFrom))
		return
	}
	waitMs := msSinceMs(waitFrom)
	// 抢到名额后再确认一次：前台可能刚好物化完。
	if st, err := os.Stat(outPath); err == nil && st.Size() > 0 {
		<-rangeScanUnitSem
		span.End("cache_hit", true, "wait_ms", waitMs)
		return
	}
	st := time.Now()
	_, err := j.p.MaterializeSegmentTrim(j.trim, j.subdir)
	elapsed := msSinceMs(st)
	<-rangeScanUnitSem
	span.End("ok", err == nil, "ms", round3(elapsed), "wait_ms", waitMs, "out_bytes", traceFileSize(outPath),
		"err", errStr(err))
}

// acquireScanIdle 只在「当前没有扫描单元在跑」时抢一个并发名额：
// 背景预热是 best-effort，绝不让扫描或请求路径等它。抢不到（或等太久）返回 false。
func acquireScanIdle(maxWait time.Duration) bool {
	deadline := time.Now().Add(maxWait)
	for {
		if len(rangeScanUnitSem) == 0 {
			select {
			case rangeScanUnitSem <- struct{}{}:
				return true
			default:
			}
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(prewarmPoll)
	}
}

// msSinceMs 返回从 t 到现在的毫秒数（trace 属性用）。
func msSinceMs(t time.Time) float64 {
	return float64(time.Since(t).Microseconds()) / 1000
}
