package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"reader/server/internal/config"
)

func TestParseStoryAnimationClip(t *testing.T) {
	clip, err := parseStoryAnimationClip("https://archive.org/download/story.mp4?start=1185&end=2990")
	if err != nil {
		t.Fatalf("parse valid clip: %v", err)
	}
	if clip == nil || clip.Start != 1185 || clip.End != 2990 || clip.Duration != 1805 {
		t.Fatalf("unexpected clip: %+v", clip)
	}

	plain, err := parseStoryAnimationClip("https://example.org/animation.gif")
	if err != nil || plain != nil {
		t.Fatalf("plain animation should not require clipping, got clip=%+v err=%v", plain, err)
	}

	invalid := []string{
		"https://archive.org/download/story.mp4?start=1",
		"https://archive.org/download/story.mp4?start=1&end=2&end=3",
		"https://archive.org/download/story.gif?start=1&end=2",
		"https://archive.org/download/story.mp4?start=-1&end=2",
		"https://archive.org/download/story.mp4?start=NaN&end=2",
		"https://archive.org/download/story.mp4?start=2&end=2",
		"https://archive.org/download/story.mp4?start=0&end=14401",
	}
	for _, rawURL := range invalid {
		if _, err := parseStoryAnimationClip(rawURL); err == nil {
			t.Errorf("expected invalid clip URL %q to be rejected", rawURL)
		}
	}
}

func TestStoryAnimationToolPathsRequireFFmpegAndFFprobe(t *testing.T) {
	rawURL := "https://archive.org/download/story.mp4?start=1&end=3"
	toolDir := t.TempDir()
	t.Setenv("PATH", toolDir)

	if _, _, err := storyAnimationToolPaths(rawURL); err == nil || !strings.Contains(err.Error(), "FFmpeg is required") {
		t.Fatalf("expected missing ffmpeg to be reported, got %v", err)
	}
	ffmpegPath := filepath.Join(toolDir, "ffmpeg")
	if err := os.WriteFile(ffmpegPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write ffmpeg stub: %v", err)
	}
	if _, _, err := storyAnimationToolPaths(rawURL); err == nil || !strings.Contains(err.Error(), "ffprobe is required") {
		t.Fatalf("expected missing ffprobe to be reported, got %v", err)
	}
	ffprobePath := filepath.Join(toolDir, "ffprobe")
	if err := os.WriteFile(ffprobePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write ffprobe stub: %v", err)
	}
	gotFFmpeg, gotFFprobe, err := storyAnimationToolPaths(rawURL)
	if err != nil || gotFFmpeg != ffmpegPath || gotFFprobe != ffprobePath {
		t.Fatalf("expected both tool paths, got ffmpeg=%q ffprobe=%q err=%v", gotFFmpeg, gotFFprobe, err)
	}
}

func TestEnqueueStoryAnimationDownloadPersistsQueue(t *testing.T) {
	srv := newTestServer(t, "1234")
	markerPath := filepath.Join(srv.cfg.DataDir, config.MountMarkerFile)
	if err := os.WriteFile(markerPath, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write mount marker: %v", err)
	}
	seedTestStory(t, srv, "story_animation_queue")

	sourceURL := "https://archive.org/download/animation.mp4"
	status, err := srv.enqueueStoryAnimationDownload(context.Background(), "story_animation_queue", sourceURL)
	if err != nil {
		t.Fatalf("enqueue animation: %v", err)
	}
	if status != "queued" {
		t.Fatalf("expected queued status, got %q", status)
	}
	var gotSource, gotStatus, nextAttempt string
	var attempts int
	if err := srv.db.QueryRow(`SELECT source_url, status, attempt_count, next_attempt_at FROM story_animation_downloads WHERE story_id = ?`, "story_animation_queue").Scan(&gotSource, &gotStatus, &attempts, &nextAttempt); err != nil {
		t.Fatalf("read persisted job: %v", err)
	}
	if gotSource != sourceURL || gotStatus != "queued" || attempts != 0 || nextAttempt == "" {
		t.Fatalf("unexpected persisted job: source=%q status=%q attempts=%d next=%q", gotSource, gotStatus, attempts, nextAttempt)
	}
	if len(srv.storyAnimationWake) != 1 {
		t.Fatalf("expected enqueue to wake the worker, wake queue length=%d", len(srv.storyAnimationWake))
	}
}

func TestStoryAnimationRangeProxyBoundsOpenEndedRequests(t *testing.T) {
	const totalSize = 2 * 1024 * 1024
	sourceData := bytes.Repeat([]byte("x"), totalSize)
	var seenRanges []string
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHeader := r.Header.Get("Range")
		seenRanges = append(seenRanges, rangeHeader)
		if !strings.HasPrefix(rangeHeader, "bytes=") {
			http.Error(w, "Range required", http.StatusBadRequest)
			return
		}
		bounds := strings.SplitN(strings.TrimPrefix(rangeHeader, "bytes="), "-", 2)
		start, err1 := strconv.Atoi(bounds[0])
		end, err2 := strconv.Atoi(bounds[1])
		if err1 != nil || err2 != nil || start < 0 || end < start || end >= len(sourceData) {
			http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(sourceData)))
		w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(sourceData[start : end+1])
	}))
	defer source.Close()

	srv := &Server{allowLoopbackImageFetch: true}
	proxy, err := srv.newStoryAnimationRangeProxy(context.Background(), source.URL+"/video.mp4?start=1&end=2")
	if err != nil {
		t.Fatalf("create range proxy: %v", err)
	}
	defer proxy.Close()

	req, err := http.NewRequest(http.MethodGet, proxy.URL+"/source", nil)
	if err != nil {
		t.Fatalf("create proxy request: %v", err)
	}
	req.Header.Set("Range", "bytes=0-")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request bounded proxy: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read bounded response: %v", readErr)
	}
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected HTTP 206, got %d: %s", resp.StatusCode, string(body))
	}
	start, end, total, err := parseStoryAnimationContentRange(resp.Header.Get("Content-Range"))
	if err != nil {
		t.Fatalf("parse proxy Content-Range: %v", err)
	}
	if start != 0 || end >= total-1 || total != totalSize || int64(len(body)) != end-start+1 {
		t.Fatalf("proxy did not bound open-ended request: range=%d-%d/%d body=%d", start, end, total, len(body))
	}
	if len(seenRanges) != 2 || seenRanges[0] != "bytes=0-0" {
		t.Fatalf("expected a 1-byte probe and one bounded request, saw %v", seenRanges)
	}
	if seenRanges[1] == "bytes=0-" || strings.HasSuffix(seenRanges[1], "-"+strconv.Itoa(totalSize-1)) {
		t.Fatalf("proxy forwarded an open-ended or whole-source request: %q", seenRanges[1])
	}
}

func TestStoryAnimationRangeProxyRejectsUpstreamIgnoringRange(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := bytes.Repeat([]byte("x"), 2*1024*1024)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer source.Close()

	srv := &Server{allowLoopbackImageFetch: true}
	proxy, err := srv.newStoryAnimationRangeProxy(context.Background(), source.URL+"/video.mp4")
	if err == nil || proxy != nil {
		if proxy != nil {
			proxy.Close()
		}
		t.Fatalf("expected source that ignores Range to be rejected")
	}
}

func TestStoryListAndDetailExposeAnimationDownloadStatus(t *testing.T) {
	srv := newTestServer(t, "1234")
	seedTestStory(t, srv, "story_animation_status")
	if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('story_animation_status_v1', 'story_animation_status', 1, '测试。', 'chk_anim_status', 'published')`); err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES ('story_animation_status_s1', 'story_animation_status_v1', 0, '测试。')`); err != nil {
		t.Fatalf("seed sentence: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := srv.db.Exec(`INSERT INTO story_animation_downloads (story_id, source_url, status, attempt_count, next_attempt_at, last_error, created_at, updated_at) VALUES (?, ?, 'queued', 0, ?, '', ?, ?)`, "story_animation_status", "https://archive.org/video.mp4", now, now, now); err != nil {
		t.Fatalf("seed animation job: %v", err)
	}

	handler := srv.Routes()
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/stories", nil)
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"animation_download_status":"queued"`) {
		t.Fatalf("story list did not expose queued status: %d %s", listRec.Code, listRec.Body.String())
	}

	detailReq := httptest.NewRequest(http.MethodGet, "/api/v1/stories/story_animation_status/versions/story_animation_status_v1", nil)
	detailRec := httptest.NewRecorder()
	handler.ServeHTTP(detailRec, detailReq)
	if detailRec.Code != http.StatusOK || !strings.Contains(detailRec.Body.String(), `"animation_download_status":"queued"`) {
		t.Fatalf("story detail did not expose queued status: %d %s", detailRec.Code, detailRec.Body.String())
	}
}

func TestDownloadClippedStoryAnimationEndToEnd(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
	}

	fixturePath := filepath.Join(t.TempDir(), "source.mp4")
	encode := exec.Command(ffmpegPath, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25", "-t", "45", "-an",
		"-c:v", "mpeg4", "-q:v", "1", "-movflags", "+faststart", "-f", "mp4", fixturePath)
	if output, err := encode.CombinedOutput(); err != nil {
		t.Fatalf("create MP4 fixture: %v: %s", err, strings.TrimSpace(string(output)))
	}
	sourceBytes, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read MP4 fixture: %v", err)
	}
	if len(sourceBytes) <= 5*1024*1024 {
		t.Fatalf("MP4 fixture is too small to exercise bounded range reads: %d bytes", len(sourceBytes))
	}

	var transferMu sync.Mutex
	var transferred int64
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "video/mp4")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(sourceBytes)))
			return
		}
		start, requestedEnd, hasEnd, rangeErr := parseStoryAnimationByteRange(r.Header.Get("Range"))
		if rangeErr != nil || start >= int64(len(sourceBytes)) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(sourceBytes)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end := int64(len(sourceBytes)) - 1
		if hasEnd && requestedEnd < end {
			end = requestedEnd
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(sourceBytes)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(sourceBytes[start : end+1])
		transferMu.Lock()
		transferred += end - start + 1
		transferMu.Unlock()
	}))
	defer source.Close()

	srv := newTestServer(t, "1234")
	if err := os.WriteFile(filepath.Join(srv.cfg.DataDir, config.MountMarkerFile), []byte("ok"), 0o644); err != nil {
		t.Fatalf("create external-disk marker: %v", err)
	}
	srv.allowLoopbackImageFetch = true
	rawURL := source.URL + "/source.mp4?start=2&end=5"
	clip, err := parseStoryAnimationClip(rawURL)
	if err != nil {
		t.Fatalf("parse clip: %v", err)
	}
	clipCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mediaURL, targetName, targetPath, err := srv.downloadClippedStoryAnimation(clipCtx, "story_animation_e2e", rawURL, *clip)
	if err != nil {
		t.Fatalf("clip remote MP4: %v", err)
	}
	if !strings.HasPrefix(mediaURL, "/media/stories/story_animation_e2e/") || filepath.Base(targetPath) != targetName {
		t.Fatalf("unexpected published clip: url=%q name=%q path=%q", mediaURL, targetName, targetPath)
	}
	stat, err := os.Stat(targetPath)
	if err != nil || stat.Size() == 0 {
		t.Fatalf("published clip is missing or empty: stat=%v err=%v", stat, err)
	}
	probe := exec.Command(ffprobePath, "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", targetPath)
	probeOutput, err := probe.Output()
	if err != nil {
		t.Fatalf("probe published clip: %v", err)
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(probeOutput)), 64)
	if err != nil || math.Abs(duration-3) > 0.25 {
		t.Fatalf("unexpected clipped duration %.3f (probe error: %v)", duration, err)
	}
	transferMu.Lock()
	defer transferMu.Unlock()
	if transferred <= 0 || transferred >= int64(len(sourceBytes)) {
		t.Fatalf("expected a partial-source transfer, received %d of %d bytes", transferred, len(sourceBytes))
	}
}
