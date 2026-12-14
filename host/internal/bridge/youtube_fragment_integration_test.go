package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// Supply the range fragments produced by YouTube's dashy extractor locally.
// This exercises the real downloader without fetching a YouTube page.
func TestRealYouTubeRangeFragments(t *testing.T) {
	ytdlp, ffmpeg := os.Getenv("VB_INTEGRATION_YTDLP"), os.Getenv("VB_INTEGRATION_FFMPEG")
	if ytdlp == "" || ffmpeg == "" {
		t.Skip("set real tool paths to test YouTube range fragments")
	}
	for _, name := range []string{"complete", "missing"} {
		t.Run(name, func(t *testing.T) {
			const payload = "abcdefghijklmnop"
			ranges := []string{"0-3", "4-7", "8-11", "12-15"}
			var requests atomic.Int32
			var missing atomic.Bool
			overlap := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := slices.Index(ranges, r.URL.Query().Get("range"))
				if i < 0 {
					http.NotFound(w, r)
					return
				}
				// Hold the first request until another arrives, without relying on timing.
				if requests.Add(1) == 2 {
					close(overlap)
				}
				select {
				case <-overlap:
				case <-time.After(5 * time.Second):
					t.Error("range requests did not overlap")
					return
				}
				if name == "missing" && i == 2 {
					missing.Store(true)
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(payload[i*4 : i*4+4]))
			}))
			defer server.Close()

			var fragments []map[string]string
			for _, span := range ranges {
				fragments = append(fragments, map[string]string{"url": server.URL + "/media?range=" + span})
			}
			info, err := json.Marshal(map[string]any{
				"id": "test", "title": "ranges", "ext": "mp4", "filesize": len(payload),
				"url": server.URL + "/media", "webpage_url": server.URL,
				"protocol": "http_dash_segments", "fragments": fragments,
			})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			metadata := filepath.Join(dir, "ranges.info.json")
			if err := os.WriteFile(metadata, info, 0600); err != nil {
				t.Fatal(err)
			}
			s := validStart()
			s.Options.ConcurrentFragments = 4
			if err := Validate(&s); err != nil {
				t.Fatal(err)
			}
			args := BuildArgs(s, dir, "", ffmpeg)
			if argument(args, "--extractor-args") != "youtube:formats=dashy" || !slices.Equal(args[len(args)-2:], []string{"--", s.URL}) {
				t.Fatal("expected YouTube dashy arguments")
			}
			// Replace the final "-- URL" and skip media repair for the synthetic bytes.
			args = append(args[:len(args)-2], "--proxy", "", "--fixup", "never", "--fragment-retries", "0", "--load-info-json", metadata)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, ytdlp, args...)
			hideWindow(cmd)
			data, err := cmd.CombinedOutput()
			parser := outputParser{outputDir: dir, progress: func(map[string]any) {}}
			_, _ = parser.Write(data)
			parser.finish()
			if name == "missing" {
				if !missing.Load() || ctx.Err() != nil || err == nil || len(parser.files) != 0 {
					t.Fatalf("expected failed download with no published file: %v\n%s", err, data)
				}
				return
			}
			if err != nil || len(parser.files) != 1 {
				t.Fatalf("expected a complete download: %v\n%s", err, data)
			}
			got, err := os.ReadFile(parser.files[0].Path)
			if err != nil || string(got) != payload {
				t.Fatalf("incorrect range assembly: %q, %v", got, err)
			}
		})
	}
}
