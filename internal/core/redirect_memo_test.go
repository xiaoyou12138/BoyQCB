package core

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 记住「原域名 → 重定向后的 CDN 域名」映射：第二次解析同站点的另一个链接时
// 直接请求 CDN 域名，不再先付一次 302 往返；CDN 失败时回落原链接。
func TestPlaylistRedirectHostMemo(t *testing.T) {
	var finalHits, entryHits atomic.Int32
	var final *httptest.Server
	final = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finalHits.Add(1)
		if strings.Contains(r.URL.Path, "broken") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
	}))
	defer final.Close()
	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entryHits.Add(1)
		http.Redirect(w, r, final.URL+r.URL.Path, http.StatusFound)
	}))
	defer entry.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	ua := "test-agent"

	// 第一次：走原链接 → 302 → CDN，学习映射
	pl, err := ResolvePlaylistOpt(client, entry.URL+"/a/index.m3u8", ua, 5*time.Second, "auto", "first", "")
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if !strings.HasPrefix(pl.URL, final.URL) {
		t.Fatalf("final URL = %q, want under %q", pl.URL, final.URL)
	}
	if entryHits.Load() != 1 || finalHits.Load() != 1 {
		t.Fatalf("first: entry=%d final=%d, want 1/1", entryHits.Load(), finalHits.Load())
	}

	// 第二次：直接走 CDN，原域名不再被访问
	pl2, err := ResolvePlaylistOpt(client, entry.URL+"/b/index.m3u8", ua, 5*time.Second, "auto", "first", "")
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if !strings.HasPrefix(pl2.URL, final.URL) {
		t.Fatalf("second final URL = %q", pl2.URL)
	}
	if entryHits.Load() != 1 {
		t.Fatalf("second 应直连 CDN，不再经过原域名: entryHits=%d", entryHits.Load())
	}

	// 第三次：CDN 上该路径 404 → 回落原域名（原域名也重定向到 final 的 404，但获取到真实状态）
	if _, err := ResolvePlaylistOpt(client, entry.URL+"/broken/index.m3u8", ua, 5*time.Second, "auto", "first", ""); err == nil {
		t.Fatalf("broken path 应返回错误")
	}
	if entryHits.Load() != 2 {
		t.Fatalf("CDN 失败后应回落原域名: entryHits=%d, want 2", entryHits.Load())
	}
}
