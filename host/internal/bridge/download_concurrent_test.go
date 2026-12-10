package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestConcurrentIdenticalDownloadsAreIsolated(t *testing.T) {
	tool := buildFixture(t)
	t.Setenv("VB_FIXTURE_MODE", "slow")
	for _, cancelFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "both-complete", true: "cancel-one"}[cancelFirst], func(t *testing.T) {
			cfg := fixtureConfig(t, tool)
			cookieRoot := t.TempDir()
			if err := PrepareCookieRoot(cookieRoot); err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
			defer stop()
			firstCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			ready := make(chan struct{}, 2)
			release := make(chan struct{})
			type result struct {
				files []string
				err   error
			}
			results := make(chan result, 2)
			for _, jobCtx := range []context.Context{firstCtx, ctx} {
				go func() {
					var once sync.Once
					files, err := Download(jobCtx, cfg, cookieRoot, validStart(), func(map[string]any) {
						once.Do(func() {
							ready <- struct{}{}
							select {
							case <-release:
							case <-ctx.Done():
							}
						})
					})
					results <- result{files, err}
				}()
			}
			for n := 0; n < 2; n++ {
				select {
				case <-ready:
				case <-ctx.Done():
					t.Fatal("both processes did not start")
				}
			}
			staging, _ := filepath.Glob(filepath.Join(cfg.OutputDir, ".videobridge-*"))
			cookies, _ := os.ReadDir(cookieRoot)
			if len(staging) != 2 || len(cookies) != 2 {
				t.Errorf("tasks shared staging/cookies: %d %d", len(staging), len(cookies))
			}
			if cancelFirst {
				cancel()
			}
			close(release)
			paths := map[string]bool{}
			cancellations := 0
			for n := 0; n < 2; n++ {
				select {
				case result := <-results:
					if result.err == context.Canceled {
						cancellations++
						continue
					}
					if result.err != nil || len(result.files) != 1 {
						t.Fatalf("download failed: %v %v", result.files, result.err)
					}
					file := result.files[0]
					if paths[file] || filepath.Dir(file) != cfg.OutputDir || strings.Contains(filepath.Base(file), "[") {
						t.Fatal("invalid/shared published path", file)
					}
					paths[file] = true
					content, err := os.ReadFile(file)
					if err != nil || string(content) != "synthetic test media" {
						t.Fatal("output corrupted", err)
					}
				case <-ctx.Done():
					t.Fatal("tasks did not finish")
				}
			}
			want := 2
			if cancelFirst {
				want = 1
			}
			outputs, _ := os.ReadDir(cfg.OutputDir)
			cookies, _ = os.ReadDir(cookieRoot)
			if len(paths) != want || len(outputs) != want || cancellations != 2-want || len(cookies) != 0 {
				t.Fatalf("missing output or cleanup: files=%d output=%d cancelled=%d cookies=%d", len(paths), len(outputs), cancellations, len(cookies))
			}
		})
	}
}
