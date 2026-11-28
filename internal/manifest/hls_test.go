package manifest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGetLatestSegmentHLSMediaPlaylist(t *testing.T) {
	m3u8 := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:100
#EXTINF:10.0,
segment100.ts
#EXTINF:10.0,
segment101.ts
#EXTINF:8.5,
segment102.ts
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(m3u8))
	}))
	defer server.Close()

	parser := newTestParser()

	segment, err := parser.GetLatestSegment(context.Background(), server.URL+"/stream/playlist.m3u8")
	if err != nil {
		t.Fatalf("GetLatestSegment error: %v", err)
	}
	if segment.MediaType != "hls" {
		t.Fatalf("MediaType = %s, want hls", segment.MediaType)
	}
	expectedURL := server.URL + "/stream/segment102.ts"
	if segment.URL != expectedURL {
		t.Fatalf("segment URL = %s, want %s", segment.URL, expectedURL)
	}
	if segment.Duration != 8.5 {
		t.Fatalf("segment duration = %v, want 8.5", segment.Duration)
	}
	// Sequence = media sequence (100) + index of last segment (2) = 102
	if segment.Sequence != 102 {
		t.Fatalf("segment sequence = %d, want 102", segment.Sequence)
	}
}

func TestGetLatestSegmentHLSMasterPlaylist(t *testing.T) {
	master := `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=1000000
media/720p.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=500000
media/480p.m3u8
`
	media := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:6
#EXT-X-MEDIA-SEQUENCE:50
#EXTINF:6.0,
seg50.ts
#EXTINF:6.0,
seg51.ts
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(master))
		case "/media/480p.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(media))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	parser := newTestParser()

	segment, err := parser.GetLatestSegment(context.Background(), server.URL+"/master.m3u8")
	if err != nil {
		t.Fatalf("GetLatestSegment error: %v", err)
	}
	if segment.MediaType != "hls" {
		t.Fatalf("MediaType = %s, want hls", segment.MediaType)
	}
	expectedURL := server.URL + "/media/seg51.ts"
	if segment.URL != expectedURL {
		t.Fatalf("segment URL = %s, want %s", segment.URL, expectedURL)
	}
	if segment.Duration != 6.0 {
		t.Fatalf("segment duration = %v, want 6.0", segment.Duration)
	}
	// Sequence = media sequence (50) + index of last segment (1) = 51
	if segment.Sequence != 51 {
		t.Fatalf("segment sequence = %d, want 51", segment.Sequence)
	}
}

func TestGetLatestSegmentHLSEmptyPlaylist(t *testing.T) {
	m3u8 := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:0
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(m3u8))
	}))
	defer server.Close()

	parser := newTestParser()

	_, err := parser.GetLatestSegment(context.Background(), server.URL+"/empty.m3u8")
	if err == nil {
		t.Fatalf("expected error for empty playlist, got nil")
	}
}

func TestGetNewSegmentsHLSLiveNotEnded(t *testing.T) {
	m3u8 := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:1
#EXTINF:10.0,
segment1.ts
#EXTINF:10.0,
segment2.ts
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(m3u8))
	}))
	defer server.Close()

	parser := newTestParser()

	batch, err := parser.GetNewSegments(context.Background(), server.URL+"/live.m3u8", nil, 5)
	if err != nil {
		t.Fatalf("GetNewSegments error: %v", err)
	}
	if batch.Ended {
		t.Fatalf("Ended = true, want false for live playlist")
	}
}

func TestGetNewSegmentsHLSEnded(t *testing.T) {
	m3u8 := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:1
#EXTINF:10.0,
segment1.ts
#EXTINF:10.0,
segment2.ts
#EXT-X-ENDLIST
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(m3u8))
	}))
	defer server.Close()

	parser := newTestParser()

	batch, err := parser.GetNewSegments(context.Background(), server.URL+"/ended.m3u8", nil, 5)
	if err != nil {
		t.Fatalf("GetNewSegments error: %v", err)
	}
	if !batch.Ended {
		t.Fatalf("Ended = false, want true for ended playlist")
	}
}

func TestGetLatestSegmentHLSRelativeURL(t *testing.T) {
	m3u8 := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXT-X-MEDIA-SEQUENCE:0
#EXTINF:10.0,
../segments/seg0.ts
#EXTINF:10.0,
../segments/seg1.ts
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(m3u8))
	}))
	defer server.Close()

	parser := newTestParser()

	segment, err := parser.GetLatestSegment(context.Background(), server.URL+"/hls/playlist.m3u8")
	if err != nil {
		t.Fatalf("GetLatestSegment error: %v", err)
	}
	// ../segments/seg1.ts relative to /hls/playlist.m3u8 resolves to /segments/seg1.ts
	expectedURL := server.URL + "/segments/seg1.ts"
	if segment.URL != expectedURL {
		t.Fatalf("segment URL = %s, want %s", segment.URL, expectedURL)
	}
	if segment.Sequence != 1 {
		t.Fatalf("segment sequence = %d, want 1", segment.Sequence)
	}
}

func TestGetLatestSegmentHLSNoMediaSequence(t *testing.T) {
	// When EXT-X-MEDIA-SEQUENCE is absent, SeqNo defaults to 0.
	// Sequence should equal the 0-based index of the last segment.
	m3u8 := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:10
#EXTINF:10.0,
segA.ts
#EXTINF:10.0,
segB.ts
#EXTINF:10.0,
segC.ts
`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(m3u8))
	}))
	defer server.Close()

	parser := newTestParser()

	segment, err := parser.GetLatestSegment(context.Background(), server.URL+"/playlist.m3u8")
	if err != nil {
		t.Fatalf("GetLatestSegment error: %v", err)
	}
	expectedURL := server.URL + "/segC.ts"
	if segment.URL != expectedURL {
		t.Fatalf("segment URL = %s, want %s", segment.URL, expectedURL)
	}
	// Sequence = 0 (default SeqNo) + 2 (last index) = 2
	if segment.Sequence != 2 {
		t.Fatalf("segment sequence = %d, want 2", segment.Sequence)
	}
}

func newHLSServer(t *testing.T, playlist string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(playlist))
	}))
	t.Cleanup(server.Close)
	return server
}

const hlsWindow = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:10
#EXTINF:2.0,
s10.ts
#EXTINF:2.0,
s11.ts
#EXTINF:2.0,
s12.ts
#EXTINF:2.0,
s13.ts
`

func TestGetNewSegmentsHLS(t *testing.T) {
	server := newHLSServer(t, hlsWindow)
	parser := newTestParser()
	url := server.URL + "/p.m3u8"
	ctx := context.Background()

	seqs := func(b *SegmentBatch) []uint64 {
		var out []uint64
		for _, s := range b.Segments {
			out = append(out, s.Sequence)
		}
		return out
	}

	t.Run("nil after returns latest only", func(t *testing.T) {
		b, err := parser.GetNewSegments(ctx, url, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := seqs(b); len(got) != 1 || got[0] != 13 || b.Skipped != 0 {
			t.Fatalf("got %v skipped=%d", got, b.Skipped)
		}
	})

	t.Run("returns all segments after reference", func(t *testing.T) {
		after := &Segment{URL: server.URL + "/s11.ts", Sequence: 11}
		b, err := parser.GetNewSegments(ctx, url, after, 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := seqs(b); len(got) != 2 || got[0] != 12 || got[1] != 13 || b.Skipped != 0 {
			t.Fatalf("got %v skipped=%d", got, b.Skipped)
		}
	})

	t.Run("nothing new", func(t *testing.T) {
		after := &Segment{URL: server.URL + "/s13.ts", Sequence: 13}
		b, err := parser.GetNewSegments(ctx, url, after, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Segments) != 0 {
			t.Fatalf("expected no segments, got %v", seqs(b))
		}
	})

	t.Run("sequence gap is reported", func(t *testing.T) {
		after := &Segment{URL: server.URL + "/s5.ts", Sequence: 5}
		b, err := parser.GetNewSegments(ctx, url, after, 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := seqs(b); len(got) != 4 || got[0] != 10 {
			t.Fatalf("got %v", got)
		}
		if b.Skipped != 4 { // 6,7,8,9
			t.Fatalf("Skipped = %d, want 4", b.Skipped)
		}
	})

	t.Run("cap keeps newest and counts dropped", func(t *testing.T) {
		after := &Segment{URL: server.URL + "/s10.ts", Sequence: 10}
		b, err := parser.GetNewSegments(ctx, url, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if got := seqs(b); len(got) != 2 || got[0] != 12 || got[1] != 13 {
			t.Fatalf("got %v", got)
		}
		if b.Skipped != 1 {
			t.Fatalf("Skipped = %d, want 1", b.Skipped)
		}
	})
}

func TestGetNewSegmentsHLSNoMediaSequence(t *testing.T) {
	server := newHLSServer(t, `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXTINF:2.0,
a.ts
#EXTINF:2.0,
b.ts
`)
	parser := newTestParser()
	// Previously analyzed segment slid out; same sequence number, different URL.
	after := &Segment{URL: server.URL + "/old.ts", Sequence: 1}
	b, err := parser.GetNewSegments(context.Background(), server.URL+"/p.m3u8", after, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Segments) != 1 || b.Segments[0].URL != server.URL+"/b.ts" {
		t.Fatalf("got %+v", b.Segments)
	}
}

func TestGetNewSegmentsHLSNoMediaSequenceSlidingWindow(t *testing.T) {
	server := newHLSServer(t, `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:2
#EXTINF:2.0,
c.ts
#EXTINF:2.0,
d.ts
#EXTINF:2.0,
e.ts
`)
	parser := newTestParser()
	// c was analyzed when the window was [a,b,c], where it had index 2.
	after := &Segment{URL: server.URL + "/c.ts", Sequence: 2}
	b, err := parser.GetNewSegments(context.Background(), server.URL+"/p.m3u8", after, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Segments) != 2 || b.Segments[0].URL != server.URL+"/d.ts" || b.Segments[1].URL != server.URL+"/e.ts" || b.Skipped != 0 {
		t.Fatalf("got %+v skipped=%d", b.Segments, b.Skipped)
	}
}

// One cycle must cost one playlist request (end detection shares the fetch).
func TestGetNewSegmentsSinglePlaylistRequest(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(hlsWindow))
	}))
	defer server.Close()

	if _, err := newTestParser().GetNewSegments(context.Background(), server.URL+"/live.m3u8", nil, 5); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("playlist requests = %d, want 1", got)
	}
}

func TestGetNewSegmentsEndedEmptyPlaylist(t *testing.T) {
	server := newHLSServer(t, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-ENDLIST\n")
	batch, err := newTestParser().GetNewSegments(context.Background(), server.URL+"/e.m3u8", nil, 5)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !batch.Ended || len(batch.Segments) != 0 {
		t.Fatalf("batch = %+v, want ended with no segments", batch)
	}
}

func TestManifestBodyLimit(t *testing.T) {
	parser := newTestParser()
	parser.maxManifestBytes = 4096
	big := hlsWindow + "#" + strings.Repeat("x", 4096) + "\n"
	server := newHLSServer(t, big)
	if _, err := parser.GetNewSegments(context.Background(), server.URL+"/big.m3u8", nil, 5); err == nil || !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("err = %v, want size limit error", err)
	}
}

func TestDASHManifestBodyLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<MPD>" + strings.Repeat(" ", 4096) + "</MPD>"))
	}))
	defer server.Close()
	parser := newTestParser()
	parser.maxManifestBytes = 4096
	if _, err := parser.GetLatestSegment(context.Background(), server.URL+"/a.mpd"); err == nil || !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("err = %v, want size limit error", err)
	}
}

// Segments use their own (longer) timeout, independent of the manifest one.
func TestFetchSegmentUsesSegmentTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte("data"))
	}))
	defer server.Close()

	p := newTestParser()
	p.httpClient = &http.Client{Timeout: 50 * time.Millisecond}
	p.segmentClient = &http.Client{Timeout: 2 * time.Second}
	if _, err := p.FetchSegment(context.Background(), server.URL+"/s.ts"); err != nil {
		t.Fatalf("segment fetch should use segment timeout: %v", err)
	}
	if _, err := p.GetNewSegments(context.Background(), server.URL+"/m.m3u8", nil, 5); err == nil {
		t.Fatalf("manifest fetch should use the short manifest timeout")
	}
}

func TestGetNewSegmentsSelfReferencingMasterPlaylist(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100\nloop.m3u8\n"))
	}))
	defer server.Close()
	if _, err := newTestParser().GetNewSegments(context.Background(), server.URL+"/loop.m3u8", nil, 5); err == nil || !strings.Contains(err.Error(), "recursion depth") {
		t.Fatalf("err = %v, want recursion depth error", err)
	}
	if got := atomic.LoadInt32(&hits); got > maxMasterDepth+1 {
		t.Fatalf("requests = %d, want <= %d", got, maxMasterDepth+1)
	}
}

// longLivePlaylist builds a media playlist like a 12h-DVR YouTube live:
// n segments of 5s with long (~350B) absolute URLs.
func longLivePlaylist(n int) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:5\n#EXT-X-MEDIA-SEQUENCE:1000\n")
	pad := strings.Repeat("a", 250)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "#EXTINF:5.000,\nhttps://rr1---sn-example.googlevideo.com/videoplayback/id/%s/seq/%d/%s.ts\n", pad, 1000+i, "x")
	}
	return b.String()
}

// A ~12h DVR playlist (>2 MiB, the old cap) parses under the default limit.
func TestLongLivePlaylistUnderDefaultLimit(t *testing.T) {
	const n = 9000
	body := longLivePlaylist(n)
	if len(body) <= 2*1024*1024 {
		t.Fatalf("fixture too small: %d bytes", len(body))
	}
	server := newHLSServer(t, body)
	parser := newTestParser()
	parser.maxManifestBytes = DefaultMaxManifestBytes

	batch, err := parser.GetNewSegments(context.Background(), server.URL+"/long.m3u8", nil, 5)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(batch.Segments) != 1 || batch.Segments[0].Sequence != 1000+n-1 {
		t.Fatalf("batch = %+v", batch)
	}
	// Following up with the previous latest segment yields only newer ones.
	after := &Segment{URL: batch.Segments[0].URL, Sequence: batch.Segments[0].Sequence}
	batch, err = parser.GetNewSegments(context.Background(), server.URL+"/long.m3u8", after, 5)
	if err != nil || len(batch.Segments) != 0 {
		t.Fatalf("batch = %+v err = %v", batch, err)
	}
}

// The same playlist is rejected when the configured cap is below its size.
func TestLongLivePlaylistOverConfiguredLimit(t *testing.T) {
	server := newHLSServer(t, longLivePlaylist(9000))
	parser := newTestParser()
	parser.maxManifestBytes = 2 * 1024 * 1024
	if _, err := parser.GetNewSegments(context.Background(), server.URL+"/long.m3u8", nil, 5); err == nil || !strings.Contains(err.Error(), "exceeds max size") {
		t.Fatalf("err = %v, want size limit error", err)
	}
}

func BenchmarkLongLivePlaylist(b *testing.B) {
	body := longLivePlaylist(9000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	parser := newTestParser()
	parser.maxManifestBytes = DefaultMaxManifestBytes
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := parser.GetNewSegments(context.Background(), server.URL+"/long.m3u8", nil, 5); err != nil {
			b.Fatal(err)
		}
	}
}
