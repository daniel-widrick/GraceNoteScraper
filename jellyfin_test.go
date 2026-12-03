package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"sync"
	"testing"
)

const testJellyfinKey = "0123456789abcdef0123456789abcdef"

// fakeJellyfin12 behaves like a Jellyfin 12 server: it accepts only the
// Authorization header and rejects the removed api_key query parameter and
// X-Emby-Token header. It records every request path it serves.
type fakeJellyfin12 struct {
	*httptest.Server
	mu    sync.Mutex
	calls []string
}

func newFakeJellyfin12(t *testing.T) *fakeJellyfin12 {
	t.Helper()
	f := &fakeJellyfin12{}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeJellyfin12) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.mu.Unlock()

	if r.URL.Query().Has("api_key") || r.Header.Get("X-Emby-Token") != "" {
		http.Error(w, "legacy authentication is not supported", http.StatusUnauthorized)
		return
	}
	if got, want := r.Header.Get("Authorization"), `MediaBrowser Token="`+testJellyfinKey+`"`; got != want {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/LiveTv/Channels":
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"Items":[{"ChannelNumber":"4.1"},{"ChannelNumber":"7.1"},{"ChannelNumber":""}]}`)
	case r.Method == http.MethodGet && r.URL.Path == "/Items/abc123/PlaybackInfo":
		io.WriteString(w, `{"PlaySessionId":"sess1","MediaSources":[{"Id":"src1","OpenToken":"tok1"}]}`)
	case r.Method == http.MethodPost && r.URL.Path == "/LiveStreams/Open":
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "want JSON body", http.StatusBadRequest)
			return
		}
		io.WriteString(w, `{"MediaSource":{"Id":"src1","LiveStreamId":"live1"}}`)
	case r.Method == http.MethodPost && r.URL.Path == "/Sessions/Playing/Stopped":
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeJellyfin12) served() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func TestFetchJellyfinChannelNumbersUsesAuthorizationHeader(t *testing.T) {
	jf := newFakeJellyfin12(t)

	got, err := fetchJellyfinChannelNumbers(jf.URL, testJellyfinKey)
	if err != nil {
		t.Fatalf("fetchJellyfinChannelNumbers: %v", err)
	}
	if len(got) != 2 || !got["4.1"] || !got["7.1"] {
		t.Fatalf("channels = %v, want 4.1 and 7.1", got)
	}
}

func TestFetchJellyfinChannelNumbersReportsResponseBody(t *testing.T) {
	jf := newFakeJellyfin12(t)

	_, err := fetchJellyfinChannelNumbers(jf.URL, "wrong-key")
	if err == nil {
		t.Fatal("expected an error for a rejected key")
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("error = %q, want status and body", err)
	}
}

func TestLiveTVChannelsProxyUsesAuthorizationHeader(t *testing.T) {
	jf := newFakeJellyfin12(t)

	rec := httptest.NewRecorder()
	handleLiveTVChannels(jf.URL, testJellyfinKey)(rec, httptest.NewRequest(http.MethodGet, "/api/livetv/channels", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"4.1"`) {
		t.Fatalf("body = %s, want channel list", rec.Body)
	}
}

func TestLiveTVTuneUsesAuthorizationHeaderAndApiKeyStreamURL(t *testing.T) {
	jellyfinTuneDelay = 0
	t.Cleanup(func() { jellyfinTuneDelay = defaultJellyfinTuneDelay })
	jf := newFakeJellyfin12(t)

	rec := httptest.NewRecorder()
	handleLiveTVTune(jf.URL, testJellyfinKey)(rec, httptest.NewRequest(http.MethodGet, "/api/livetv/tune?id=abc123", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body)
	}

	var resp struct {
		URL           string `json:"url"`
		PlaySessionID string `json:"playSessionId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding tune response: %v", err)
	}
	if resp.PlaySessionID != "sess1" {
		t.Fatalf("playSessionId = %q, want sess1", resp.PlaySessionID)
	}

	stream, err := neturl.Parse(resp.URL)
	if err != nil {
		t.Fatalf("parsing stream URL: %v", err)
	}
	q := stream.Query()
	if q.Has("api_key") {
		t.Fatalf("stream URL still uses the removed api_key parameter: %s", resp.URL)
	}
	if q.Get("ApiKey") != testJellyfinKey {
		t.Fatalf("stream URL ApiKey = %q, want the configured key", q.Get("ApiKey"))
	}
	if stream.Path != "/Videos/abc123/master.m3u8" || q.Get("MediaSourceId") != "src1" ||
		q.Get("PlaySessionId") != "sess1" || q.Get("LiveStreamId") != "live1" {
		t.Fatalf("stream URL = %s, want handshake values carried through", resp.URL)
	}

	want := []string{"GET /Items/abc123/PlaybackInfo", "POST /LiveStreams/Open"}
	if got := jf.served(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("Jellyfin calls = %v, want %v", got, want)
	}
}

func TestLiveTVStopUsesAuthorizationHeader(t *testing.T) {
	jf := newFakeJellyfin12(t)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/livetv/stop", strings.NewReader(`{"PlaySessionId":"sess1"}`))
	handleLiveTVStop(jf.URL, testJellyfinKey)(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want Jellyfin's 204 passed through", rec.Code)
	}
}
