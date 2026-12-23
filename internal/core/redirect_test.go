package core

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 源站可能把播放列表重定向到另一域名；重定向后列表里的相对地址必须按最终地址解析。
func TestResolvePlaylistFollowsRedirectBase(t *testing.T) {
	var final *httptest.Server
	final = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/index.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
		case "/v2/master.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\nsub/media.m3u8\n"))
		case "/v2/sub/media.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer final.Close()

	entry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start.m3u8":
			http.Redirect(w, r, final.URL+"/media/index.m3u8", http.StatusFound)
		case "/master.m3u8":
			http.Redirect(w, r, final.URL+"/v2/master.m3u8", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer entry.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	ua := "test-agent"

	// 单级媒体列表：整体重定向，片段行是相对路径。
	pl, err := ResolvePlaylistOpt(client, entry.URL+"/start.m3u8", ua, 5*time.Second, "auto", "first", "")
	if err != nil {
		t.Fatalf("resolve redirected media playlist: %v", err)
	}
	wantMedia := final.URL + "/media/index.m3u8"
	if pl.URL != wantMedia {
		t.Errorf("playlist URL = %q, want %q", pl.URL, wantMedia)
	}
	if got, want := pl.Base, final.URL+"/media"; got != want {
		t.Errorf("playlist base = %q, want %q", got, want)
	}
	segs, _ := ParseSegments(pl.Content)
	if len(segs) != 1 {
		t.Fatalf("got %d segments, want 1", len(segs))
	}
	if got, want := AbsFromDir(pl.Base, segs[0].Name), final.URL+"/media/seg0.ts"; got != want {
		t.Errorf("resolved segment URL = %q, want %q", got, want)
	}

	// 主索引整体重定向后，相对子索引也应基于新域名解析。
	pl, err = ResolvePlaylistOpt(client, entry.URL+"/master.m3u8", ua, 5*time.Second, "auto", "first", "")
	if err != nil {
		t.Fatalf("resolve redirected master playlist: %v", err)
	}
	wantSub := final.URL + "/v2/sub/media.m3u8"
	if pl.URL != wantSub {
		t.Errorf("sub playlist URL = %q, want %q", pl.URL, wantSub)
	}
	if got, want := pl.Base, final.URL+"/v2/sub"; got != want {
		t.Errorf("sub playlist base = %q, want %q", got, want)
	}
	segs, _ = ParseSegments(pl.Content)
	if len(segs) != 1 {
		t.Fatalf("got %d sub segments, want 1", len(segs))
	}
	if got, want := AbsFromDir(pl.Base, segs[0].Name), final.URL+"/v2/sub/seg0.ts"; got != want {
		t.Errorf("resolved sub segment URL = %q, want %q", got, want)
	}
}
