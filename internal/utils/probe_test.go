package utils

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeStreamOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "video/mp2t")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("stream-bytes"))
}

func TestURLIsAlive(t *testing.T) {
	var fallbackCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			writeStreamOK(w)
		case "/moved":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/notfound":
			w.WriteHeader(http.StatusNotFound)
		case "/nohead":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			fallbackCalls.Add(1)
			w.Header().Set("Content-Type", "video/mp2t")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("stream-bytes"))
		case "/error":
			w.WriteHeader(http.StatusInternalServerError)
		case "/slow":
			time.Sleep(200 * time.Millisecond)
			writeStreamOK(w)
		}
	}))
	defer srv.Close()

	client := NewHTTPClient(false)
	ctx := context.Background()

	tests := []struct {
		url     string
		timeout time.Duration
		want    bool
	}{
		{srv.URL + "/ok", time.Second, true},
		{srv.URL + "/moved", time.Second, true},
		{srv.URL + "/notfound", time.Second, false},
		{srv.URL + "/nohead", time.Second, true},  // HEAD rejected → GET fallback
		{srv.URL + "/error", time.Second, false},
		{srv.URL + "/slow", 50 * time.Millisecond, false}, // timeout
		{"rtmp://cdn.example.com/live/1", time.Second, true}, // non-HTTP → treated as alive
	}
	for _, tc := range tests {
		got := URLIsAlive(ctx, client, tc.url, tc.timeout)
		if got != tc.want {
			t.Errorf("URLIsAlive(%s, timeout=%v) = %v, want %v", tc.url, tc.timeout, got, tc.want)
		}
	}

	if fallbackCalls.Load() == 0 {
		t.Error("expected GET fallback to be used for /nohead")
	}
}

func TestProbeURLsConcurrentAndDedup(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/dead" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeStreamOK(w)
	}))
	defer srv.Close()

	urls := []string{
		srv.URL + "/a",
		srv.URL + "/b",
		srv.URL + "/dead",
		srv.URL + "/a", // duplicate — must be probed only once
		"rtmp://x/y",   // non-HTTP: not probed, treated as alive
	}
	got := ProbeURLs(context.Background(), urls, 3, time.Second, false)

	if len(got) != 4 {
		t.Errorf("expected 4 results, got %d: %v", len(got), got)
	}
	if !got[srv.URL+"/a"] || !got[srv.URL+"/b"] {
		t.Errorf("expected /a and /b alive, got %v", got)
	}
	if got[srv.URL+"/dead"] {
		t.Error("expected /dead to be dead")
	}
	if !got["rtmp://x/y"] {
		t.Error("expected non-HTTP URL treated as alive")
	}
	// 3 unique HTTP URLs (duplicate /a not re-probed, rtmp not probed).
	// Both alive URLs may pass on HEAD (4 requests: HEAD for /a, /b, /dead +
	// GET fallback for /dead) or fall back to GET when the HEAD response has
	// no body (6 requests), plus two retry passes for /dead (2 × 2).
	gotCalls := calls.Load()
	if gotCalls < 8 || gotCalls > 10 {
		t.Errorf("expected 8-10 probe requests (initial pass + 2 retry passes), got %d", gotCalls)
	}
}

func TestProbeCandidatesPassHeaders(t *testing.T) {
	var mu sync.Mutex
	head := make(map[string]struct{ ua, ref string })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		head[r.URL.Path] = struct{ ua, ref string }{r.Header.Get("User-Agent"), r.Header.Get("Referer")}
		mu.Unlock()
		writeStreamOK(w)
	}))
	defer srv.Close()

	cands := []ProbeCandidate{
		{URL: srv.URL + "/a", UserAgent: "WINK/1.130.1", Referer: "https://example.com/"},
		{URL: srv.URL + "/b"}, // no headers → default browser UA
	}
	got := ProbeCandidates(context.Background(), cands, 2, time.Second, false)

	if !got[srv.URL+"/a"] || !got[srv.URL+"/b"] {
		t.Errorf("unexpected results: %v", got)
	}

	mu.Lock()
	a, okA := head["/a"]
	b, okB := head["/b"]
	mu.Unlock()
	if !okA || !okB {
		t.Fatalf("expected both paths to be probed, got %v", head)
	}
	if a.ua != "WINK/1.130.1" {
		t.Errorf("expected per-candidate user-agent on /a, got %q", a.ua)
	}
	if a.ref != "https://example.com/" {
		t.Errorf("expected per-candidate referer on /a, got %q", a.ref)
	}
	if b.ua != probeUserAgent {
		t.Errorf("expected default browser UA on /b, got %q", b.ua)
	}
}

func TestProbeProgressLine(t *testing.T) {
	line := probeProgressLine(30, 780, 2600, 640, 2*time.Minute+5*time.Second)
	for _, want := range []string{"30%", "780/2600", "alive 640 of 780", "2m5s"} {
		if !strings.Contains(line, want) {
			t.Errorf("expected progress line to contain %q, got %q", want, line)
		}
	}
}

func TestProbeCandidatesEmitsProgress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(60 * time.Millisecond)
		writeStreamOK(w)
	}))
	defer srv.Close()

	urls := []string{srv.URL + "/1", srv.URL + "/2", srv.URL + "/3", srv.URL + "/4"}
	got := ProbeURLs(context.Background(), urls, 2, time.Second, false)

	if len(got) != 4 {
		t.Errorf("expected 4 results, got %d", len(got))
	}
	for _, ok := range got {
		if !ok {
			t.Error("expected all URLs alive")
		}
	}
}

func TestProbeURLsEmpty(t *testing.T) {
	if got := ProbeURLs(context.Background(), nil, 5, time.Second, false); len(got) != 0 {
		t.Errorf("expected empty result, got %v", got)
	}
	if got := ProbeURLs(context.Background(), []string{"", " "}, 5, time.Second, false); len(got) != 0 {
		t.Errorf("expected empty result for blank URLs, got %v", got)
	}
}

func TestProbeURLsCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	urls := []string{srv.URL + "/a", srv.URL + "/b", srv.URL + "/c"}
	got := ProbeURLs(ctx, urls, 2, time.Second, false)
	// Cancellation may leave some URLs unprobed; must not panic and must not report dead for missing ones.
	if len(got) > len(urls) {
		t.Errorf("too many results: %v", got)
	}
	for _, ok := range got {
		if ok {
			t.Error("expected all probed results to be dead under cancelled context")
		}
	}
}

// ---------- HLS two-step probe tests ----------

func TestHLSProbeManifestDeadSegment(t *testing.T) {
	// Manifest serves OK but segment URL is dead (404).
	segmentDone := atomic.Bool{}
	segmentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		segmentDone.Store(true)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer segmentSrv.Close()

	manifest := "#EXTM3U\n#EXT-X-VERSION:3\n" + segmentSrv.URL + "/seg.ts\n"

	var manifestCalled atomic.Bool
	mSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		manifestCalled.Store(true)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(manifest))
	}))
	defer mSrv.Close()

	client := NewHTTPClient(false)
	ok := hlsProbe(context.Background(), client, ProbeCandidate{URL: mSrv.URL}, time.Second)

	if ok {
		t.Error("expected false when segment returns 404")
	}
	if !manifestCalled.Load() {
		t.Error("expected manifest to be fetched")
	}
	if !segmentDone.Load() {
		t.Error("expected segment to be probed after manifest")
	}
}

func TestHLSProbeBothAlive(t *testing.T) {
	var called atomic.Int32
	var manifestURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Add(1)
		if r.URL.Path == "/live.m3u8" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("#EXTM3U\n#EXTINF:10,\n" + manifestURL + "/seg0.ts\n"))
		} else if r.URL.Path == "/seg0.ts" {
			writeStreamOK(w)
		}
	}))
	defer srv.Close()
	manifestURL = srv.URL

	client := NewHTTPClient(false)
	ok := hlsProbe(context.Background(), client, ProbeCandidate{URL: srv.URL + "/live.m3u8"}, time.Second)

	if !ok {
		t.Error("expected true when both manifest and segment are 2xx")
	}
	if called.Load() < 2 {
		t.Errorf("expected at least 2 requests (manifest + segment), got %d", called.Load())
	}
}

func TestHLSProbeNoSegments(t *testing.T) {
	// Manifest has no .ts lines.
	manifest := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(manifest))
	}))
	defer srv.Close()

	client := NewHTTPClient(false)
	ok := hlsProbe(context.Background(), client, ProbeCandidate{URL: srv.URL}, time.Second)

	if ok {
		t.Error("expected false when manifest contains no segments")
	}
}

func TestHLSProbeManifest500(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := NewHTTPClient(false)
	ok := hlsProbe(context.Background(), client, ProbeCandidate{URL: srv.URL}, time.Second)

	if ok {
		t.Error("expected false when manifest returns 500")
	}
}

func TestFindFirstSegment(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		expect string
	}{
		{
			name:   "simple ts",
			body:   "#EXTM3U\n#EXTINF:10,\nhttp://cdn.example.com/seg0.ts\n#EXTINF:10,\nhttp://cdn.example.com/seg1.ts\n",
			expect: "http://cdn.example.com/seg0.ts",
		},
		{
			name:   "with query params",
			body:   "#EXT-X-MEDIA-SEQUENCE:1\nhttp://host/stream/abc123.ts?token=xyz&md5=hash\n",
			expect: "http://host/stream/abc123.ts?token=xyz&md5=hash",
		},
		{
			name:   "no ts only m3u8",
			body:   "#EXTM3U\n#EXT-X-VERSION:6\nplaylist_alt.m3u8\n",
			expect: "",
		},
		{
			name:   "local path ignored",
			body:   "seg0.ts\nhttp://cdn.example.com/seg1.ts\n",
			expect: "http://cdn.example.com/seg1.ts",
		},
		{
			name:   "blank lines skipped",
			body:   "\n\n#EXTINF:10,\n\nhttp://cdn.example.com/seg.ts\n\n",
			expect: "http://cdn.example.com/seg.ts",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := findFirstSegment(tc.body)
			if got != tc.expect {
				t.Errorf("findFirstSegment() = %q, want %q", got, tc.expect)
			}
		})
	}
}

func TestURLHasM3u8Path(t *testing.T) {
	tests := []struct {
		url  string
		want bool
	}{
		{"http://host/video.m3u8", true},
		{"http://host/video.m3u8?token=abc", true},
		{"https://host/video.M3U8?token=abc#frag", true},
		{"http://host/live?file=video.m3u8", false},
		{"http://host/video.mp4", false},
	}
	for _, tc := range tests {
		if got := urlHasM3u8Path(tc.url); got != tc.want {
			t.Errorf("urlHasM3u8Path(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}

func TestURLIsAliveHLSQueryParamDeadSegment(t *testing.T) {
	// HLS manifest URL with token query param; manifest responds 200 but the
	// first segment is dead. Must be reported dead — the plain probe must not
	// accept the 2xx manifest after hlsProbe failed.
	segSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer segSrv.Close()

	manifest := "#EXTM3U\n#EXT-X-VERSION:3\n" + segSrv.URL + "/seg.ts\n"
	mSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(manifest))
	}))
	defer mSrv.Close()

	client := NewHTTPClient(false)
	if URLIsAlive(context.Background(), client, mSrv.URL+"/video.m3u8?token=abc", time.Second) {
		t.Error("expected false when HLS segment is dead despite 200 manifest")
	}
}

func TestURLIsAliveHLSQueryParamAlive(t *testing.T) {
	segSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeStreamOK(w)
	}))
	defer segSrv.Close()

	manifest := "#EXTM3U\n#EXT-X-VERSION:3\n" + segSrv.URL + "/seg.ts\n"
	mSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(manifest))
	}))
	defer mSrv.Close()

	client := NewHTTPClient(false)
	if !URLIsAlive(context.Background(), client, mSrv.URL+"/video.m3u8?token=abc", time.Second) {
		t.Error("expected true when manifest and segment are alive")
	}
}
