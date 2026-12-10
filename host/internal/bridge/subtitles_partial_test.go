package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSubtitleReportKeepsValidFilesAfterInvalidEntries(t *testing.T) {
	root := t.TempDir()
	valid := filepath.Join(root, "Title [id].zh-Hant.srt")
	if err := os.WriteFile(valid, []byte("1\n00:00:00,000 --> 00:00:01,000\n正體中文\n"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.srt")
	if err := os.WriteFile(outside, []byte("must not be published"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &outputParser{outputDir: root}
	p.line("WARNING: Unable to download video subtitles for 'en': HTTP Error 429: Too Many Requests")
	report, _ := json.Marshal(map[string]any{"id": "id", "paths": []string{outside, filepath.Join(root, "missing.srt"), valid, valid}})
	p.line("VB_SUBS " + string(report))
	output := t.TempDir()
	files, err := finishSubtitleDownload(p, output, Options{Format: "subtitles"}, nil)
	if len(files) != 1 || err == nil || asFailure(err).Code != "RATE_LIMITED" || filepath.Base(files[0]) != "Title.zh-Hant.srt" {
		t.Fatalf("partial output lost: %v %v", files, err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("outside file modified", err)
	}
}

func TestSubtitleConversionFailureKeepsOtherFiles(t *testing.T) {
	root := t.TempDir()
	files := []downloadedFile{{Path: filepath.Join(root, "Title [id].en.vtt"), ID: "id"}, {Path: filepath.Join(root, "Title [id].zh-TW.srt"), ID: "id"}}
	for _, file := range files {
		if err := os.WriteFile(file.Path, []byte("subtitle fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	saved, err := finishSubtitles(files, t.TempDir(), Options{Format: "subtitles", SubtitleFormat: "srt"})
	if len(saved) != 1 || !strings.HasSuffix(saved[0], ".zh-TW.srt") || err == nil || asFailure(err).Code != "SUBTITLE_DOWNLOAD_FAILED" {
		t.Fatalf("conversion failure removed other subtitles: %v %v", saved, err)
	}
}

func TestSubtitleErrorPriority(t *testing.T) {
	p := &outputParser{}
	p.line("WARNING: [youtube] JavaScript runtime unavailable")
	p.line("ERROR: Unable to download video subtitles for 'en': HTTP Error 403: Forbidden token=synthetic-secret")
	p.line("WARNING: connection interrupted")
	_, err := finishSubtitleDownload(p, t.TempDir(), Options{Format: "subtitles"}, fmt.Errorf("exit 1"))
	if err == nil || asFailure(err).Code != "ACCESS_DENIED" || strings.Contains(err.Error(), "synthetic-secret") {
		t.Fatalf("fatal subtitle error obscured or raw diagnostics leaked: %v", err)
	}
	// --ignore-errors can exit successfully after an extractor error without files.
	p = &outputParser{}
	p.line("ERROR: Sign in to confirm you're not a bot")
	_, err = finishSubtitleDownload(p, t.TempDir(), Options{Format: "subtitles"}, nil)
	if err == nil || asFailure(err).Code != "AUTH_REQUIRED" {
		t.Fatalf("ignored extractor error became success/missing subtitles: %v", err)
	}
	p = &outputParser{}
	p.line("ERROR: [generic] Unexpected extractor failure")
	_, err = finishSubtitleDownload(p, t.TempDir(), Options{Format: "subtitles"}, nil)
	if err == nil || asFailure(err).Code != "DOWNLOAD_FAILED" {
		t.Fatalf("unclassified extractor error lost under --ignore-errors: %v", err)
	}
	p = &outputParser{}
	p.line("ERROR: Unable to parse subtitle track")
	_, err = finishSubtitleDownload(p, t.TempDir(), Options{Format: "subtitles"}, nil)
	if err == nil || asFailure(err).Code != "SUBTITLE_DOWNLOAD_FAILED" {
		t.Fatalf("unclassified subtitle error misclassified: %v", err)
	}
}

func TestSubtitlePartialNativeEvent(t *testing.T) {
	t.Setenv("VB_FIXTURE_MODE", "subtitles-partial")
	cfg := fixtureConfig(t, buildFixture(t))
	root := t.TempDir()
	if err := PrepareCookieRoot(root); err != nil {
		t.Fatal(err)
	}
	input, requestPipe := io.Pipe()
	responsePipe, output := io.Pipe()
	defer requestPipe.Close()
	defer responsePipe.Close()
	done := make(chan error, 1)
	server := &Server{Config: cfg, CookieRoot: root}
	go func() { done <- server.Serve(input, output); output.Close() }()
	start := validStart()
	start.Options = Options{Format: "subtitles", SubtitleAuto: true}
	writer := &Writer{Out: requestPipe}
	if err := writer.Send("partial-1", "download.start", start); err != nil {
		t.Fatal(err)
	}
	for {
		data, err := ReadFrame(responsePipe)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "synthetic-secret") {
			t.Fatal("raw credential-bearing diagnostics leaked")
		}
		var event struct {
			Type    string `json:"type"`
			Payload struct {
				Files []string `json:"files"`
				Code  string   `json:"code"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatal(err)
		}
		if event.Type == "download.failed" || event.Type == "download.completed" {
			t.Fatal("wrong terminal event", event.Type)
		}
		if event.Type == "download.partial" {
			if len(event.Payload.Files) != 1 || event.Payload.Code != "RATE_LIMITED" {
				t.Fatal("missing partial result", string(data))
			}
			if _, err := os.Stat(event.Payload.Files[0]); err != nil {
				t.Fatal("file missing after terminal event", err)
			}
			break
		}
	}
	requestPipe.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Host did not exit")
	}
}

// Exercise the real yt-dlp subtitle request loop and FFmpeg conversion. One
// matching track returns HTTP 403/429 while a Traditional Chinese track works.
// Test both language orders, including failure before any successful download.
func TestRealSubtitlePartialDownload(t *testing.T) {
	ytdlp, ffmpeg := os.Getenv("VB_INTEGRATION_YTDLP"), os.Getenv("VB_INTEGRATION_FFMPEG")
	if ytdlp == "" || ffmpeg == "" {
		t.Skip("real tools not configured")
	}
	var mediaRequests atomic.Int32
	for _, status := range []int{403, 429} {
		for _, badFirst := range []bool{true, false} {
			for _, format := range []string{"srt", "vtt"} {
				t.Run(fmt.Sprintf("%d/badFirst=%t/%s", status, badFirst, format), func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						switch r.URL.Path {
						case "/watch", "/all-fail":
							w.Header().Set("Content-Type", "text/html")
							good := `<track kind="subtitles" src="/chinese.vtt" srclang="zh-Hant">`
							bad := `<track kind="subtitles" src="/broken.vtt" srclang="en">`
							tracks := good + bad
							if badFirst {
								tracks = bad + good
							}
							if r.URL.Path == "/all-fail" {
								tracks = bad
							}
							fmt.Fprint(w, `<html><title>Partial subtitles</title><video src="/media.mp4">`+tracks+`</video></html>`)
						case "/chinese.vtt":
							w.Header().Set("Content-Type", "text/vtt")
							fmt.Fprint(w, "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\n正體中文字幕\n")
						case "/broken.vtt":
							http.Error(w, "synthetic-secret-never-log", status)
						case "/media.mp4":
							mediaRequests.Add(1)
							http.Error(w, "must not download media", 403)
						default:
							http.NotFound(w, r)
						}
					}))
					defer server.Close()
					root := t.TempDir()
					if err := PrepareCookieRoot(root); err != nil {
						t.Fatal(err)
					}
					cfg := Config{OutputDir: t.TempDir(), YTDLPPath: ytdlp, FFmpegPath: ffmpeg}
					start := validStart()
					start.URL = server.URL + "/watch"
					start.Options = Options{Format: "subtitles", SubtitleLanguage: "zh-en", SubtitleFormat: format, SubtitleAuto: true}
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					files, err := Download(ctx, cfg, root, start, func(map[string]any) {})
					expected := "ACCESS_DENIED"
					if status == 429 {
						expected = "RATE_LIMITED"
					}
					if len(files) != 1 || err == nil || asFailure(err).Code != expected {
						t.Fatalf("expected saved Chinese + %s, got %v %v", expected, files, err)
					}
					content, readErr := os.ReadFile(files[0])
					if readErr != nil || !strings.Contains(string(content), "正體中文字幕") || !strings.HasSuffix(files[0], ".zh-Hant."+format) || strings.Contains(filepath.Base(files[0]), "[") {
						t.Fatalf("invalid published subtitle: %v %v", files, readErr)
					}
					start.URL = server.URL + "/all-fail"
					files, err = Download(ctx, cfg, root, start, func(map[string]any) {})
					if len(files) != 0 || err == nil || asFailure(err).Code != expected || strings.Contains(err.Error(), "synthetic-secret") {
						t.Fatalf("all-failed task mislabeled or leaked diagnostics: %v %v", files, err)
					}
					entries, _ := os.ReadDir(root)
					outputs, _ := os.ReadDir(cfg.OutputDir)
					if len(entries) != 0 || len(outputs) != 1 {
						t.Fatal("temporary files/cookies retained")
					}
				})
			}
		}
	}
	if mediaRequests.Load() != 0 {
		t.Fatal("subtitle-only task requested video data")
	}
}

func TestRealManualSubtitlesWithFailingAutoCaptions(t *testing.T) {
	ytdlp, ffmpeg := os.Getenv("VB_INTEGRATION_YTDLP"), os.Getenv("VB_INTEGRATION_FFMPEG")
	if ytdlp == "" || ffmpeg == "" {
		t.Skip("real tools not configured")
	}
	var autoRequests, duplicateAutoRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manual.vtt":
			w.Header().Set("Content-Type", "text/vtt")
			fmt.Fprint(w, "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\n正體中文\n")
		case "/auto.vtt":
			autoRequests.Add(1)
			http.Error(w, "rate limited", 429)
		case "/duplicate-auto.vtt":
			duplicateAutoRequests.Add(1)
			http.Error(w, "manual track should be preferred", 403)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	// A local extraction fixture separates manual and automatic tracks without
	// depending on YouTube access, a live account, or the site's current limits.
	info := map[string]any{
		"id": "fixture", "title": "Manual and auto", "extractor": "generic", "webpage_url": server.URL,
		"url": server.URL + "/media.mp4", "ext": "mp4",
		"subtitles": map[string]any{"zh-Hant": []map[string]string{{"url": server.URL + "/manual.vtt", "ext": "vtt"}}},
		"automatic_captions": map[string]any{
			"en":      []map[string]string{{"url": server.URL + "/auto.vtt", "ext": "vtt"}},
			"zh-Hant": []map[string]string{{"url": server.URL + "/duplicate-auto.vtt", "ext": "vtt"}},
		},
	}
	infoFile := filepath.Join(t.TempDir(), "info.json")
	data, _ := json.Marshal(info)
	if err := os.WriteFile(infoFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, includeAuto := range []bool{false, true} {
		start := validStart()
		start.Options = Options{Format: "subtitles", SubtitleLanguage: "zh-en", SubtitleFormat: "srt", SubtitleAuto: includeAuto}
		downloadDir := t.TempDir()
		args := BuildArgs(start, downloadDir, "", ffmpeg)
		args = append(args[:len(args)-2], "--load-info-json", infoFile)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, ytdlp, args...)
		p := &outputParser{outputDir: downloadDir, progress: func(map[string]any) {}}
		cmd.Stdout, cmd.Stderr = p, p
		runErr := runCommand(cmd)
		cancel()
		p.finish()
		files, err := finishSubtitleDownload(p, t.TempDir(), start.Options, runErr)
		if len(files) != 1 {
			t.Fatalf("manual subtitle lost with auto=%t: %v", includeAuto, err)
		}
		if includeAuto && (err == nil || asFailure(err).Code != "RATE_LIMITED") {
			t.Fatalf("auto failure not surfaced: %v", err)
		}
		if !includeAuto && (err != nil || autoRequests.Load() != 0) {
			t.Fatalf("disabled auto captions were requested: %v", err)
		}
	}
	if autoRequests.Load() != 1 || duplicateAutoRequests.Load() != 0 {
		t.Fatal("unexpected auto caption requests")
	}
}
