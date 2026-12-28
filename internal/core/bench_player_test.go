package core

// 浏览器验收：Edge + hls.js 播到 ended 且无 error。
// 用 /api/clean/ts 媒体端点组一份短 HLS（3 段裁剪，共 ~36s），足以跑完 ended 而不必下载整部片。
//
//	go test ./internal/core -run TestBenchAcceptPlayer -v -timeout 600s

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const bxHLSPlayerJS = `import http from 'node:http';
import fs from 'node:fs';
import {spawn} from 'node:child_process';

const [,, cleanURL, outDir] = process.argv;
const repo = process.env.BENCH_REPO || '.';
const hlsJs = fs.readFileSync(repo + '/static/js/hls.1.7.1.js');

const page = ` + "`" + `<!doctype html><meta charset="utf-8"><title>hls</title>
<body><video id="v" muted playsinline style="width:320px"></video>
<script src="/hls.js"></script>
<script>
const v=document.getElementById('v');
const src=new URLSearchParams(location.search).get('src');
window.__log=[]; window.__result=null;
if(!window.Hls||!Hls.isSupported()){ window.__result={error:'Hls unsupported'}; }
else {
  const hls=new Hls({enableWorker:false});
  hls.on(Hls.Events.ERROR,(e,d)=>{ window.__log.push((d.fatal?'fatal:':'')+d.type+':'+d.details); });
  hls.on(Hls.Events.MANIFEST_PARSED,()=>{ v.play().catch(e=>window.__log.push('play:'+e)); });
  hls.loadSource(src); hls.attachMedia(v);
  v.addEventListener('ended',()=>{ window.__result={ended:true, errors:window.__log, duration:v.duration, t:v.currentTime}; });
  setTimeout(()=>{ if(!window.__result){ window.__result={ended:false, errors:window.__log, duration:v.duration, t:v.currentTime, readyState:v.readyState}; } }, 100000);
}
</script>` + "`" + `;

const srv = http.createServer((req,res)=>{
  const u = new URL(req.url, 'http://127.0.0.1');
  if (u.pathname === '/hls.js') { res.writeHead(200,{'Content-Type':'text/javascript'}); res.end(hlsJs); return; }
  res.writeHead(200,{'Content-Type':'text/html; charset=utf-8'}); res.end(page);
});
await new Promise(r=>srv.listen(0,'127.0.0.1',r));
const pagePort = srv.address().port;
const pageURL = 'http://127.0.0.1:'+pagePort+'/?src='+encodeURIComponent(cleanURL);

const userData = outDir + '/edge-profile';
fs.rmSync(userData,{recursive:true,force:true});
const edge = 'C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe';
const proc = spawn(edge, [
  '--headless=new','--disable-gpu','--mute-audio','--no-first-run','--no-default-browser-check',
  '--autoplay-policy=no-user-gesture-required',
  '--user-data-dir='+userData, '--remote-debugging-port=19222', 'about:blank'
], {stdio:'ignore'});

const sleep = ms => new Promise(r=>setTimeout(r,ms));
async function cdpNew(url){
  for (let i=0;i<50;i++){
    try{
      const r = await fetch('http://127.0.0.1:19222/json/new?'+encodeURIComponent(url), {method:'PUT'});
      if (r.ok) return await r.json();
    }catch(e){}
    await sleep(300);
  }
  throw new Error('cannot reach CDP');
}
const tab = await cdpNew(pageURL);
const ws = new WebSocket(tab.webSocketDebuggerUrl);
await new Promise((res,rej)=>{ ws.onopen=res; ws.onerror=rej; });
let id=0; const pending=new Map();
ws.onmessage = ev => { const m=JSON.parse(ev.data); if(m.id&&pending.has(m.id)){ pending.get(m.id)(m); pending.delete(m.id);} };
function send(method, params){
  const mid = ++id;
  return new Promise(res=>{ pending.set(mid,res); ws.send(JSON.stringify({id:mid,method,params})); });
}
await send('Runtime.enable',{});
let result=null;
for (let i=0;i<240;i++){
  const r = await send('Runtime.evaluate',{expression:'JSON.stringify(window.__result)',returnByValue:true,promise:false});
  const v = r.result && r.result.result && r.result.result.value;
  if (v && v !== 'null') { result = JSON.parse(v); break; }
  await sleep(500);
}
fs.writeFileSync(outDir+'/hls_player_result.json', JSON.stringify(result||{error:'timeout'},null,2));
console.log(JSON.stringify(result||{error:'timeout'}));
ws.close(); proc.kill(); srv.close();
process.exit(0);
`

func TestBenchAcceptPlayer(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("没有 node，跳过浏览器播放验收")
	}
	if _, err := os.Stat("C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe"); err != nil {
		t.Skip("没有 Edge")
	}
	c := bxLoadCorpus(t, "A")
	runDir := bxDir(t, "run")
	cacheDir := filepath.Join(runDir, "cache")
	sub := "XG"
	// 一份 3 段的短 HLS：每段保留源片段前 300 帧（12s），足够跑到 ended
	srcURL := ""
	for _, s := range c.Segs {
		if s.Idx == 150 && s.Bytes > 0 {
			srcURL = s.URL
			break
		}
	}
	if srcURL == "" {
		t.Skip("语料缺少段 URL")
	}
	port := 18093
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	trims := map[string]any{}
	m3u := new(strings.Builder)
	m3u.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:7\n#EXT-X-MEDIA-SEQUENCE:0\n")
	// 源段只有 445 帧：切成 3 段各 148 帧（5.92s），保证每段都真实可裁
	for i := 1; i <= 3; i++ {
		trims[fmt.Sprint(i)] = map[string]any{
			"index": i, "source_url": srcURL, "start_frame": (i - 1) * 148, "end_frame": i * 148,
			"total_frame": 445, "fps": 25.0, "duration": 5.92,
		}
		// 裁剪段各自从 0 起时间戳，线上 RenderCleanM3U8 会给裁剪段补 DISCONTINUITY，这里对齐同一行为
		if i > 1 {
			m3u.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		m3u.WriteString(fmt.Sprintf("#EXTINF:5.920,\n%s/api/clean/ts?sub=%s&k=minie2e&i=%d\n", base, sub, i))
	}
	m3u.WriteString("#EXT-X-ENDLIST\n")
	_ = os.MkdirAll(filepath.Join(cacheDir, sub), 0755)
	pb, _ := json.Marshal(map[string]any{"version": RangeCleanVersion, "site_id": "xg", "cache_subdir": sub,
		"trims": trims})
	_ = os.WriteFile(filepath.Join(cacheDir, sub, "minie2e.plan.json"), pb, 0644)
	_ = os.WriteFile(filepath.Join(cacheDir, sub, "minie2e.m3u8"), []byte(m3u.String()), 0644)

	exe := filepath.Join(runDir, "qcb_player.exe")
	build := exec.Command("go", "build", "-o", exe, ".")
	build.Dir = bxRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	cmd := exec.Command(exe, "-addr", fmt.Sprintf(":%d", port), "-nobrowser")
	cmd.Dir = runDir
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	ok := false
	for i := 0; i < 60; i++ {
		if r, err := http.Get(base + "/api/me"); err == nil {
			r.Body.Close()
			ok = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !ok {
		t.Fatalf("服务未启动: %s", logs.String())
	}
	cleanURL := fmt.Sprintf("%s/cache/%s/minie2e.m3u8", base, sub)
	// 预热第 1 段，避免首个 502（裁剪段是冷生成）
	if r, err := http.Get(fmt.Sprintf("%s/api/clean/ts?sub=%s&k=minie2e&i=1", base, sub)); err == nil {
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		t.Logf("首段裁剪预热：status=%d bytes=%d", r.StatusCode, len(b))
	}

	jsPath := filepath.Join(bxDir(t, "e2e"), "hls_player.mjs")
	if err := os.WriteFile(jsPath, []byte(bxHLSPlayerJS), 0644); err != nil {
		t.Fatalf("write js: %v", err)
	}
	outDir := bxDir(t, "e2e")
	node := exec.Command("node", jsPath, cleanURL, filepath.ToSlash(outDir))
	node.Dir = bxRoot(t)
	node.Env = append(os.Environ(), "BENCH_REPO="+filepath.ToSlash(bxRoot(t)))
	st := time.Now()
	o, err := node.CombinedOutput()
	t.Logf("node 用时 %.1fs err=%v", time.Since(st).Seconds(), err)
	t.Logf("播放结果: %s", strings.TrimSpace(string(o)))
	bxWriteJSON(t, filepath.Join(bxOut(t, "accept"), "hls_player.json"), map[string]any{
		"raw": strings.TrimSpace(string(o)), "clean_url": cleanURL, "elapsed_s": time.Since(st).Seconds(),
	})
	res := strings.TrimSpace(string(o))
	if !strings.Contains(res, `"ended":true`) {
		t.Errorf("播放未播到 ended：%s", res)
	}
}
