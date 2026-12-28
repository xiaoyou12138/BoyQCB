package core

// S5 首播实测（改前/改后都能跑：只用 HTTP 端点 + 磁盘产物，不碰 S5 的新 API）：
// 走真进程 /api/clean 触发一次扫描，然后按播放器的顺序请求第一个裁剪段（/api/clean/ts），
// 分别记录「立刻起播」与「等预热完成后起播」的耗时，同时采样 /api/clean 的 p50/p95。
//
//	go test ./internal/core -run TestS5FirstPlayHTTP -v -timeout 900s
//	QCB_S5_LABEL=before|after   QCB_S5_ROUNDS=3
//	产物：docs/range-clean/bench/s5/<label>/firstplay_http.json

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// s5EnvStr 读环境变量（默认值）；放在本文件里，因为本文件在 S5 改动前后都要能编译。
func s5EnvStr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// s5ColdClean 发一次 /api/clean，返回 (耗时, code, msg, cacheURL)。
func s5ColdClean(t *testing.T, cl *http.Client, base, entry string) (float64, int, string, string) {
	t.Helper()
	ms, body, err := s3HTTPGet(cl, base+"/api/clean?url="+entry)
	if err != nil {
		t.Fatalf("/api/clean: %v", err)
	}
	var res struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		URL  string `json:"url"`
	}
	_ = json.Unmarshal(body, &res)
	return ms, res.Code, res.Msg, res.URL
}

// s5KeyOf 从净化列表 URL 里取出缓存键（不含 .m3u8），与 /api/clean/ts 的 k 参数一致。
func s5KeyOf(cacheURL string) string {
	base := filepath.Base(strings.TrimSpace(cacheURL))
	return strings.TrimSuffix(base, ".m3u8")
}

// TestS5FirstPlayHTTP 扫描 → 首个裁剪段请求：立刻起播 vs 预热完成后起播。
func TestS5FirstPlayHTTP(t *testing.T) {
	label := s5EnvStr("QCB_S5_LABEL", "run")
	rounds := s1EnvInt("QCB_S5_ROUNDS", 3)
	rtt := time.Duration(s1EnvInt("QCB_S5_RTT_MS", 40)) * time.Millisecond
	bps := s1EnvInt("QCB_S5_BPS", 4<<20)
	if os.Getenv("QCB_S5_SKIP_HTTP") != "" {
		t.Skip("QCB_S5_SKIP_HTTP 已设置")
	}

	c := bxLoadCorpus(t, "A")
	srcDir := bxDir(t, "srcA")
	www := bxDir(t, "s3www") // 与 S3 实验共用同一份静态目录（幂等复制）
	for _, s := range c.Segs {
		if s.File == "" {
			continue
		}
		dst := filepath.Join(www, s.File)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		s3CopyFile(t, filepath.Join(srcDir, s.File), dst)
	}
	rp := s3StartReplay(t, www, rtt, bps)

	runDir := bxDir(t, "s5run_"+label)
	dataDir := filepath.Join(runDir, "data")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(bxRoot(t), "data"))
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		s3CopyFile(t, filepath.Join(bxRoot(t), "data", e.Name()), filepath.Join(dataDir, e.Name()))
	}
	var tpl AdTemplate
	tplB, err := os.ReadFile(filepath.Join(bxRoot(t), "docs", "range-clean", "bench", "ledger", "template_filmA.json"))
	if err != nil {
		t.Fatalf("读模板: %v", err)
	}
	if err := json.Unmarshal(tplB, &tpl); err != nil {
		t.Fatalf("解析模板: %v", err)
	}
	tplAny := map[string]any{}
	tplJSON, _ := json.Marshal(tpl)
	_ = json.Unmarshal(tplJSON, &tplAny)
	var raw map[string]any
	if err := jsonUnmarshalFile(filepath.Join(dataDir, "rules.json"), &raw); err != nil {
		t.Fatalf("读 rules.json: %v", err)
	}
	labSite := map[string]any{
		"id": "s3lab", "name": "S5 实验", "parse_type": "both",
		"url_prefix": "127.0.0.1", "url_prefixes": []any{"127.0.0.1"},
		"cache_subdir": "S3", "index_mode": "auto", "detect_mode": "sequence",
		"stream_pick": "first", "enabled": true, "sort": 99,
		"ad_templates": []any{tplAny},
	}
	if sites, ok := raw["sites"].([]any); ok {
		raw["sites"] = append(sites, labSite)
	}
	if b, err := json.MarshalIndent(raw, "", "  "); err == nil {
		if err := os.WriteFile(filepath.Join(dataDir, "rules.json"), b, 0644); err != nil {
			t.Fatalf("写 rules.json: %v", err)
		}
	}

	exe := filepath.Join(runDir, "qcb_s5.exe")
	build := exec.Command("go", "build", "-o", exe, ".")
	build.Dir = bxRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v %s", err, out)
	}
	port := s3FreePort(t)
	tracePath := filepath.Join(runDir, fmt.Sprintf("trace_server_%s.jsonl", label))
	_ = os.Remove(tracePath)
	cmd := exec.Command(exe, "-addr", fmt.Sprintf(":%d", port), "-nobrowser")
	cmd.Dir = runDir
	cmd.Env = append(os.Environ(), "QCB_TRACE_JSONL="+tracePath)
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	up := false
	for i := 0; i < 100; i++ {
		if resp, err := http.Get(base + "/api/me"); err == nil {
			resp.Body.Close()
			up = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !up {
		t.Fatalf("服务未起来：%s", logs.String())
	}
	cl := &http.Client{Timeout: 120 * time.Second}
	cacheDir := filepath.Join(runDir, "cache")
	scanDir := filepath.Join(cacheDir, "S3", "scans")

	// side-B：预热过的入口，用来量「接口是否被挤」
	plB := filepath.Join(www, "pl_s5_b.m3u8")
	s3WritePlaylist(t, plB, rp.URL, c)
	entryB := rp.URL + "/pl_s5_b.m3u8"
	if _, body, err := s3HTTPGet(cl, base+"/api/clean?url="+entryB); err != nil {
		t.Fatalf("预热 B: %v", err)
	} else {
		t.Logf("预热 B: %s", strings.TrimSpace(string(body)))
	}
	s3WaitScans(t, scanDir, 1, 180*time.Second)

	idle := &s3Lat{}
	for i := 0; i < 40; i++ {
		if ms, _, err := s3HTTPGet(cl, base+"/api/clean?url="+entryB); err == nil {
			idle.add(time.Duration(ms * 1000 * 1000))
		}
		time.Sleep(20 * time.Millisecond)
	}

	rows := []map[string]any{}
	for r := 1; r <= rounds; r++ {
		// 每轮都清 trim 产物：trim 的缓存键不含净化列表 key，不清就会跨轮命中，
		// 把「预热有没有生效」量成「上一轮留下的产物」。
		_ = os.RemoveAll(filepath.Join(cacheDir, "S3", "trims"))
		plA := filepath.Join(www, fmt.Sprintf("pl_s5_a_r%d.m3u8", r))
		s3WritePlaylist(t, plA, rp.URL, c)
		entryA := fmt.Sprintf("%s/pl_s5_a_r%d.m3u8", rp.URL, r)
		before := s3CountScans(t, scanDir)

		coldMs, code, msg, cacheURL := s5ColdClean(t, cl, base, entryA)
		if code != 200 {
			t.Fatalf("冷请求 code=%d msg=%s", code, msg)
		}
		key := s5KeyOf(cacheURL)
		scanStart := time.Now()

		// 扫描期间持续打 side-B（热路径），直到扫描记录落盘
		during := &s3Lat{}
		scanMs := -1.0
		for time.Since(scanStart) < 180*time.Second {
			if s3CountScans(t, scanDir) > before {
				scanMs = float64(time.Since(scanStart).Microseconds()) / 1000
				break
			}
			if ms, _, err := s3HTTPGet(cl, base+"/api/clean?url="+entryB); err == nil {
				during.add(time.Duration(ms * 1000 * 1000))
			}
			time.Sleep(20 * time.Millisecond)
		}
		if scanMs < 0 {
			t.Fatalf("轮%d：180s 内没等到扫描记录", r)
		}

		// 计划 sidecar 由「后台重建」写出（扫描记录落盘之后还有一次 os.Remove + Clean），
		// 这里等它出现 —— 这也是播放器真正能拿到裁剪列表的时刻。
		var plan *CleanPlan
		planWait := time.Now()
		for time.Since(planWait) < 120*time.Second {
			if pl := ReadCleanPlan(cacheDir, "S3", key); pl != nil && len(pl.Trims) > 0 {
				plan = pl
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if plan == nil {
			t.Fatalf("轮%d：120s 内没等到 plan/trims（key=%s）", r, key)
		}
		planReadyAt := time.Now()
		planReadyMs := float64(time.Since(scanStart).Microseconds()) / 1000
		idxs := make([]int, 0, len(plan.Trims))
		for idx := range plan.Trims {
			idxs = append(idxs, idx)
		}
		sort.Ints(idxs)
		first := plan.Trims[idxs[0]]
		firstPath := TrimCachePath(cacheDir, "S3", first)

		tsURL := func(idx int) string {
			return fmt.Sprintf("%s/api/clean/ts?sub=S3&k=%s&i=%d", base, key, idx)
		}
		// 奇偶轮交替量两种「用户何时请求首个裁剪段」：
		//   immediate = 拿到裁剪列表就立刻要（改后可能撞上正在跑的预热，会等它的锁）；
		//   delayed3s = 3s 后才要（模拟播放器先把前面几十个远端段缓冲过去）。
		mode := "immediate"
		if r%2 == 0 {
			mode = "delayed3s"
			// 从「裁剪列表可拿到」算起再等 3s：模拟播放器先把前面几十个远端段缓冲过去，
			// 等真正请求到这个裁剪段时已经过了几秒（而不是刚拿到列表就要）。
			if remain := time.Duration(3000)*time.Millisecond - time.Since(planReadyAt); remain > 0 {
				time.Sleep(remain)
			}
		}
		immediateMs, imBody, imErr := s3HTTPGet(cl, tsURL(idxs[0]))
		if imErr != nil {
			t.Fatalf("轮%d 首段请求失败: %v", r, imErr)
		}
		imBodyStr := strings.TrimSpace(string(imBody))
		if len(imBodyStr) > 120 {
			imBodyStr = imBodyStr[:120]
		}
		prewarmWait := time.Now()
		for time.Since(prewarmWait) < 90*time.Second {
			if st, err := os.Stat(firstPath); err == nil && st.Size() > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		prewarmDoneMs := float64(time.Since(scanStart).Microseconds()) / 1000
		warmMs, warmBody, warmErr := s3HTTPGet(cl, tsURL(idxs[0]))
		if warmErr != nil {
			t.Fatalf("轮%d 预热后请求失败: %v", r, warmErr)
		}
		warmBodyStr := strings.TrimSpace(string(warmBody))
		if len(warmBodyStr) > 120 {
			warmBodyStr = warmBodyStr[:120]
		}

		// 非首个裁剪段：S5 不预热它，仍走同步物化（说明收益边界）
		secondMs := -1.0
		if len(idxs) > 1 {
			secondPath := TrimCachePath(cacheDir, "S3", plan.Trims[idxs[1]])
			_ = os.Remove(secondPath) // 确保是冷路径
			secondMs, _, _ = s3HTTPGet(cl, tsURL(idxs[1]))
		}

		row := map[string]any{
			"round": r, "mode": mode, "cold_clean_ms": round3(coldMs), "scan_ms": round3(scanMs),
			"plan_ready_ms": round3(planReadyMs),
			"trims": idxs, "first_trim": first.Index, "first_frames": first.EndFrame - first.StartFrame,
			"immediate_ts_ms": round3(immediateMs), "warm_ts_ms": round3(warmMs),
			"first_request_ts_ms": round3(immediateMs),
			"immediate_body": imBodyStr, "warm_body": warmBodyStr,
			"second_trim": func() int {
				if len(idxs) > 1 {
					return idxs[1]
				}
				return -1
			}(), "second_ts_ms": round3(secondMs),
			"prewarm_done_ms": round3(prewarmDoneMs),
			"prewarmed":        fileSize(firstPath) > 0,
			"during":           during.summary(), "idle": idle.summary(),
		}
		rows = append(rows, row)
		t.Logf("轮%d[%s] 冷=%.0fms 扫描=%.0fms ｜ 首段%d(%d 帧) 首请求=%.1fms 预热后再请求=%.1fms ｜ 预热完成 @%.0fms（扫描后 +%.0fms，已物化=%v）｜ 第2段%d=%.1fms ｜ 扫描中 /api/clean p50=%.1f/p95=%.1f n=%d",
			r, mode, coldMs, scanMs, first.Index, first.EndFrame-first.StartFrame, immediateMs, warmMs,
			prewarmDoneMs, prewarmDoneMs-scanMs, fileSize(firstPath) > 0,
			rows[len(rows)-1]["second_trim"], secondMs,
			s3Pct(during.durs, 50), s3Pct(during.durs, 95), len(during.durs))
	}
	bxWriteJSON(t, filepath.Join(bxOut(t, "s5", label), "firstplay_http.json"), map[string]any{
		"label": label, "rtt_ms": rtt.Milliseconds(), "bps": bps, "idle": idle.summary(), "rounds": rows,
	})
}
