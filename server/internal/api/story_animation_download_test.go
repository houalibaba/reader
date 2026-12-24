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

func TestTryDownloadClippedStoryAnimationByRangesAdmitsLongClipAndRejectsOverLimit(t *testing.T) {
	const targetClipBytes int64 = 1_134_000_000
	const overLimitBytes = storyAnimationMaxTransferBytes + 1
	var requestsMu sync.Mutex
	probeRequests := map[string]int{}
	rangeRequests := map[string]int{}
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		objectSize := targetClipBytes * 2
		if r.URL.Path == "/long.mp4" && r.URL.RawQuery != "" {
			objectSize = targetClipBytes
		}
		if r.URL.Path == "/over-limit.mp4" {
			objectSize = overLimitBytes
		}
		if r.Header.Get("Range") == "bytes=0-0" {
			requestsMu.Lock()
			probeRequests[r.URL.Path]++
			requestsMu.Unlock()
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", objectSize))
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("x"))
			return
		}
		requestsMu.Lock()
		rangeRequests[r.URL.Path]++
		requestsMu.Unlock()
		http.Error(w, "stop after transfer-limit admission", http.StatusServiceUnavailable)
	}))
	defer source.Close()

	srv := newTestServer(t, "1234")
	if err := os.WriteFile(filepath.Join(srv.cfg.DataDir, config.MountMarkerFile), []byte("ok"), 0o644); err != nil {
		t.Fatalf("create external-disk marker: %v", err)
	}
	srv.allowLoopbackImageFetch = true
	storyDir := filepath.Join(srv.cfg.MediaDir(), "stories", "story_animation_large_limit")
	if err := os.MkdirAll(storyDir, 0o755); err != nil {
		t.Fatalf("create story media directory: %v", err)
	}
	clip := storyAnimationClip{Start: 0, End: 5, Duration: 5}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, _, handled, err := srv.tryDownloadClippedStoryAnimationByRanges(ctx, "story_animation_large_limit", source.URL+"/long.mp4?start=0&end=5", clip, "unused-ffmpeg", "unused-ffprobe", storyDir)
	if !handled || err == nil || !strings.Contains(err.Error(), "download source range") {
		t.Fatalf("expected the 1.134 GB clip to enter bounded Range download before the test server stopped it, handled=%t err=%v", handled, err)
	}
	_, _, _, handled, err = srv.tryDownloadClippedStoryAnimationByRanges(ctx, "story_animation_over_limit", source.URL+"/over-limit.mp4?start=0&end=5", clip, "unused-ffmpeg", "unused-ffprobe", storyDir)
	if handled || err != nil {
		t.Fatalf("expected a clip above 2 GiB to fall back without a direct download, handled=%t err=%v", handled, err)
	}

	requestsMu.Lock()
	defer requestsMu.Unlock()
	if probeRequests["/long.mp4"] != 2 || rangeRequests["/long.mp4"] != 3 {
		t.Fatalf("expected two probes and three bounded retry requests for the admitted long clip, probes=%d ranges=%d", probeRequests["/long.mp4"], rangeRequests["/long.mp4"])
	}
	if probeRequests["/over-limit.mp4"] != 1 || rangeRequests["/over-limit.mp4"] != 0 {
		t.Fatalf("over-limit clip should stop after its size probe, probes=%d ranges=%d", probeRequests["/over-limit.mp4"], rangeRequests["/over-limit.mp4"])
	}
	entries, err := os.ReadDir(storyDir)
	if err != nil {
		t.Fatalf("read story media directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed partial download left temporary files behind: %v", entries)
	}
}

func TestStoryAnimationUntrimmedSourceURLRemovesClipParameters(t *testing.T) {
	rawURL := "https://archive.org/download/story.mp4?token=a%2Fb&end=4315&start=3780&download=1"
	want := "https://archive.org/download/story.mp4?token=a%2Fb&download=1"
	got, err := storyAnimationUntrimmedSourceURL(rawURL)
	if err != nil {
		t.Fatalf("build untrimmed source URL: %v", err)
	}
	if got != want {
		t.Fatalf("unexpected untrimmed source URL: got %q, want %q", got, want)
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
	var seenQueries []string
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHeader := r.Header.Get("Range")
		seenRanges = append(seenRanges, rangeHeader)
		seenQueries = append(seenQueries, r.URL.RawQuery)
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
	if got := resp.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("proxy should advertise its verified byte-range support, got Accept-Ranges=%q", got)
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
	if len(seenQueries) != 2 || seenQueries[0] != "" || seenQueries[1] != "" {
		t.Fatalf("clip parameters must not reach the source server, saw queries %v", seenQueries)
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

type storyAnimationRepeatedByteReader struct{}

func (storyAnimationRepeatedByteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func TestDownloadQueuedStoryAnimationAcceptsRemoteMediaOver64MiB(t *testing.T) {
	const payloadSize int64 = 64*1024*1024 + 1024
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.FormatInt(payloadSize, 10))
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		if _, err := io.CopyN(w, storyAnimationRepeatedByteReader{}, payloadSize); err != nil {
			t.Errorf("stream large animation fixture: %v", err)
		}
	}))
	defer source.Close()

	srv := newTestServer(t, "1234")
	if err := os.WriteFile(filepath.Join(srv.cfg.DataDir, config.MountMarkerFile), []byte("ok"), 0o644); err != nil {
		t.Fatalf("create external-disk marker: %v", err)
	}
	srv.allowLoopbackImageFetch = true
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mediaURL, targetName, targetPath, err := srv.downloadQueuedStoryAnimation(ctx, "story_animation_large", source.URL+"/video.mp4")
	if err != nil {
		t.Fatalf("download animation above the former 64 MiB cap: %v", err)
	}
	if !strings.HasPrefix(mediaURL, "/media/stories/story_animation_large/") || filepath.Base(targetPath) != targetName {
		t.Fatalf("unexpected published animation: url=%q name=%q path=%q", mediaURL, targetName, targetPath)
	}
	stat, err := os.Stat(targetPath)
	if err != nil || stat.Size() != payloadSize {
		t.Fatalf("large animation was not fully stored: size=%v err=%v", func() int64 {
			if stat == nil {
				return -1
			}
			return stat.Size()
		}(), err)
	}
}

func TestDownloadQueuedStoryAnimationRejectsRemoteMediaOver512MiB(t *testing.T) {
	const declaredSize = storyAnimationMaxRemoteBytes + 1
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.FormatInt(declaredSize, 10))
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
	}))
	defer source.Close()

	srv := newTestServer(t, "1234")
	if err := os.WriteFile(filepath.Join(srv.cfg.DataDir, config.MountMarkerFile), []byte("ok"), 0o644); err != nil {
		t.Fatalf("create external-disk marker: %v", err)
	}
	srv.allowLoopbackImageFetch = true
	_, _, _, err := srv.downloadQueuedStoryAnimation(context.Background(), "story_animation_too_large", source.URL+"/video.mp4")
	if err == nil || !strings.Contains(err.Error(), "512 MiB") {
		t.Fatalf("expected a clear 512 MiB rejection, got %v", err)
	}
	storyDir := filepath.Join(srv.cfg.MediaDir(), "stories", "story_animation_too_large")
	if _, err := os.Stat(storyDir); !os.IsNotExist(err) {
		t.Fatalf("oversized animation should be rejected before creating a story media directory, stat err=%v", err)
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

	fixtureDir := t.TempDir()
	fixturePath := filepath.Join(fixtureDir, "source.mp4")
	encode := exec.Command(ffmpegPath, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25", "-t", "45", "-an",
		"-c:v", "mpeg4", "-q:v", "9", "-g", "25", "-f", "mp4", fixturePath)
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
	const clipStart, clipEnd = 30, 35
	archiveClipPath := filepath.Join(fixtureDir, "archive-server-clipped.mp4")
	archiveClip := exec.Command(ffmpegPath, "-hide_banner", "-loglevel", "error", "-y",
		"-ss", strconv.Itoa(clipStart), "-i", fixturePath, "-t", strconv.Itoa(clipEnd-clipStart), "-an",
		"-c", "copy", "-avoid_negative_ts", "make_zero", "-movflags", "+faststart", "-f", "mp4", archiveClipPath)
	if output, err := archiveClip.CombinedOutput(); err != nil {
		t.Fatalf("create Archive.org-style server-side clip: %v: %s", err, strings.TrimSpace(string(output)))
	}
	archiveClipBytes, err := os.ReadFile(archiveClipPath)
	if err != nil {
		t.Fatalf("read Archive.org-style server-side clip: %v", err)
	}
	var transferMu sync.Mutex
	var transferred int64
	var seenQueries []string
	var seenRanges []string
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		objectBytes := sourceBytes
		if r.URL.Query().Has("start") || r.URL.Query().Has("end") {
			objectBytes = archiveClipBytes
		}
		transferMu.Lock()
		seenQueries = append(seenQueries, r.URL.RawQuery)
		seenRanges = append(seenRanges, r.Header.Get("Range"))
		transferMu.Unlock()
		w.Header().Set("Content-Type", "video/mp4")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(objectBytes)))
			return
		}
		start, requestedEnd, hasEnd, rangeErr := parseStoryAnimationByteRange(r.Header.Get("Range"))
		if rangeErr != nil || start >= int64(len(objectBytes)) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(objectBytes)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end := int64(len(objectBytes)) - 1
		if hasEnd && requestedEnd < end {
			end = requestedEnd
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(objectBytes)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(objectBytes[start : end+1])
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
	rawURL := fmt.Sprintf("%s/source.mp4?start=%d&end=%d", source.URL, clipStart, clipEnd)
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
	if err != nil || math.Abs(duration-float64(clipEnd-clipStart)) > 0.25 {
		t.Fatalf("unexpected clipped duration %.3f (probe error: %v)", duration, err)
	}
	wantFrames := storyAnimationDecodedFrameMD5s(t, ffmpegPath, archiveClipPath)
	gotFrames := storyAnimationDecodedFrameMD5s(t, ffmpegPath, targetPath)
	framesMatch := false
	if len(gotFrames) >= len(wantFrames) && len(gotFrames)-len(wantFrames) <= 2 {
		for offset := 0; offset <= len(gotFrames)-len(wantFrames) && offset <= 2; offset++ {
			match := true
			for i := range wantFrames {
				if gotFrames[offset+i] != wantFrames[i] {
					match = false
					break
				}
			}
			if match {
				framesMatch = true
				break
			}
		}
	}
	if !framesMatch {
		t.Fatalf("downloaded clip (%d frames) does not contain the complete requested source segment (%d frames) within two GOP-boundary frames", len(gotFrames), len(wantFrames))
	}
	transferMu.Lock()
	if transferred != int64(len(archiveClipBytes)+2) || transferred >= int64(len(sourceBytes)) {
		transferMu.Unlock()
		t.Fatalf("expected two 1-byte probes plus the complete clipped object, received %d bytes (clip=%d full=%d)", transferred, len(archiveClipBytes), len(sourceBytes))
	}
	if len(seenQueries) < 3 || len(seenRanges) != len(seenQueries) || seenRanges[0] != "bytes=0-0" || seenRanges[1] != "bytes=0-0" {
		transferMu.Unlock()
		t.Fatalf("expected clip and untrimmed one-byte probes followed by clipped-object ranges, saw ranges=%v queries=%v", seenRanges, seenQueries)
	}
	var downloadedRangeBytes int64
	for i, value := range seenRanges[2:] {
		start, end, hasEnd, rangeErr := parseStoryAnimationByteRange(value)
		if rangeErr != nil || !hasEnd || start != downloadedRangeBytes || end-start+1 > storyAnimationMaxRangeBytes {
			transferMu.Unlock()
			t.Fatalf("range %q is not a contiguous bounded download at request %d", value, i+1)
		}
		downloadedRangeBytes += end - start + 1
	}
	if downloadedRangeBytes != int64(len(archiveClipBytes)) {
		transferMu.Unlock()
		t.Fatalf("downloaded ranges cover %d bytes, want clipped object size %d", downloadedRangeBytes, len(archiveClipBytes))
	}
	untrimmedProbeCount := 0
	for i, query := range seenQueries {
		if query == "" && i == 1 {
			untrimmedProbeCount++
			continue
		}
		if query != fmt.Sprintf("start=%d&end=%d", clipStart, clipEnd) {
			transferMu.Unlock()
			t.Fatalf("server-side clip query was not preserved: got %q", query)
		}
	}
	if untrimmedProbeCount != 1 {
		transferMu.Unlock()
		t.Fatalf("expected exactly one untrimmed one-byte size probe, saw queries %v", seenQueries)
	}
	transferMu.Unlock()
}

func TestDownloadRangeSourceFallsBackForUntrimmedSource(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
	}

	fixtureDir := t.TempDir()
	sourcePath := filepath.Join(fixtureDir, "full-source.mp4")
	encode := exec.Command(ffmpegPath, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25", "-t", "45", "-an",
		"-c:v", "mpeg4", "-q:v", "9", "-g", "25", "-movflags", "+faststart", sourcePath)
	if output, err := encode.CombinedOutput(); err != nil {
		t.Fatalf("create untrimmed MP4 fixture: %v: %s", err, strings.TrimSpace(string(output)))
	}
	sourceBytes, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read untrimmed MP4 fixture: %v", err)
	}
	if len(sourceBytes) <= 5*1024*1024 {
		t.Fatalf("full-source fixture is too small to exercise the guarded range proxy: %d bytes", len(sourceBytes))
	}

	var transferMu sync.Mutex
	var transferred int64
	var seenQueries []string
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		transferMu.Lock()
		seenQueries = append(seenQueries, r.URL.RawQuery)
		transferMu.Unlock()
		start, end, hasEnd, rangeErr := parseStoryAnimationByteRange(r.Header.Get("Range"))
		if rangeErr != nil || !hasEnd || start >= int64(len(sourceBytes)) {
			http.Error(w, "valid range required", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if end >= int64(len(sourceBytes)) {
			end = int64(len(sourceBytes)) - 1
		}
		w.Header().Set("Content-Type", "video/mp4")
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
	rawURL := source.URL + "/video.mp4?start=30&end=35"
	clip, err := parseStoryAnimationClip(rawURL)
	if err != nil {
		t.Fatalf("parse clip: %v", err)
	}
	clipCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mediaURL, targetName, targetPath, err := srv.downloadClippedStoryAnimation(clipCtx, "story_animation_untrimmed", rawURL, *clip)
	if err != nil {
		t.Fatalf("download and locally clip untrimmed source: %v", err)
	}
	if !strings.HasPrefix(mediaURL, "/media/stories/story_animation_untrimmed/") || filepath.Base(targetPath) != targetName {
		t.Fatalf("unexpected published clip: url=%q name=%q path=%q", mediaURL, targetName, targetPath)
	}
	probe := exec.Command(ffprobePath, "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", targetPath)
	probeOutput, err := probe.Output()
	if err != nil {
		t.Fatalf("probe locally clipped MP4: %v", err)
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(probeOutput)), 64)
	if err != nil || math.Abs(duration-5) > 0.25 {
		t.Fatalf("unexpected locally clipped duration %.3f (probe error: %v)", duration, err)
	}
	transferMu.Lock()
	defer transferMu.Unlock()
	if transferred >= int64(len(sourceBytes)) {
		t.Fatalf("guarded proxy downloaded too much of the full source: %d of %d bytes", transferred, len(sourceBytes))
	}
	var sawClipProbe, sawUntrimmedProbe bool
	for _, query := range seenQueries {
		switch query {
		case "start=30&end=35":
			sawClipProbe = true
		case "":
			sawUntrimmedProbe = true
		default:
			t.Fatalf("unexpected query sent to range source: %q", query)
		}
	}
	if !sawClipProbe || !sawUntrimmedProbe {
		t.Fatalf("expected clip and untrimmed range probes, saw queries %v", seenQueries)
	}
}

func storyAnimationDecodedFrameMD5s(t *testing.T, ffmpegPath, videoPath string) []string {
	t.Helper()
	cmd := exec.Command(ffmpegPath, "-hide_banner", "-loglevel", "error", "-i", videoPath, "-map", "0:v:0", "-f", "framemd5", "-")
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("decode video frame hashes for %s: %v", videoPath, err)
	}
	var hashes []string
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",")
		hashes = append(hashes, strings.TrimSpace(fields[len(fields)-1]))
	}
	return hashes
}
