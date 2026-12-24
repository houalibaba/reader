package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	storyAnimationMaxAttempts       = 8
	storyAnimationMaxClipSeconds    = 4 * 60 * 60
	storyAnimationMaxTransferBytes  = int64(2 * 1024 * 1024 * 1024)
	storyAnimationMaxRemoteBytes    = int64(512 * 1024 * 1024)
	storyAnimationMaxRangeBytes     = int64(4 * 1024 * 1024)
	storyAnimationRetryBase         = time.Minute
	storyAnimationDownloadTimeout   = 6 * time.Hour
	storyAnimationStorageCheckEvery = 15 * time.Second
)

type storyAnimationClip struct {
	Start    float64
	End      float64
	Duration float64
}

type storyAnimationDownloadJob struct {
	StoryID   string
	SourceURL string
	Attempts  int
}

func parseStoryAnimationClip(rawURL string) (*storyAnimationClip, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid animation URL: %w", err)
	}
	query := parsed.Query()
	startValues, hasStart := query["start"]
	endValues, hasEnd := query["end"]
	if !hasStart && !hasEnd {
		return nil, nil
	}
	if !hasStart || !hasEnd || len(startValues) != 1 || len(endValues) != 1 {
		return nil, errors.New("animation clip requires exactly one start and end value")
	}
	if !strings.EqualFold(filepath.Ext(parsed.Path), ".mp4") {
		return nil, errors.New("time-clipped animation URL must reference an MP4 file")
	}
	start, err := strconv.ParseFloat(strings.TrimSpace(startValues[0]), 64)
	if err != nil || math.IsNaN(start) || math.IsInf(start, 0) || start < 0 {
		return nil, errors.New("animation clip start must be a finite non-negative number")
	}
	end, err := strconv.ParseFloat(strings.TrimSpace(endValues[0]), 64)
	if err != nil || math.IsNaN(end) || math.IsInf(end, 0) || end <= start {
		return nil, errors.New("animation clip end must be finite and later than start")
	}
	duration := end - start
	if duration > storyAnimationMaxClipSeconds {
		return nil, fmt.Errorf("animation clip duration exceeds the %d-hour limit", storyAnimationMaxClipSeconds/3600)
	}
	return &storyAnimationClip{Start: start, End: end, Duration: duration}, nil
}

// storyAnimationUntrimmedSourceURL removes Reader's clip boundaries before the
// source is fetched. Some hosts, including Archive.org, apply start/end on the
// server, which would otherwise make FFmpeg seek into an already-trimmed file.
func storyAnimationUntrimmedSourceURL(rawURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", fmt.Errorf("invalid animation URL: %w", err)
	}
	if parsed.RawQuery == "" {
		return parsed.String(), nil
	}

	kept := make([]string, 0)
	for _, part := range strings.Split(parsed.RawQuery, "&") {
		rawKey := strings.SplitN(part, "=", 2)[0]
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			return "", fmt.Errorf("invalid animation URL query: %w", err)
		}
		if key == "start" || key == "end" {
			continue
		}
		kept = append(kept, part)
	}
	parsed.RawQuery = strings.Join(kept, "&")
	if len(kept) == 0 {
		parsed.ForceQuery = false
	}
	return parsed.String(), nil
}

func (s *Server) enqueueStoryAnimationDownload(ctx context.Context, storyID, rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", nil
	}
	if isYouTubeStoryAnimationURL(rawURL) {
		return "", errors.New("YouTube animations are not downloaded locally")
	}
	if _, err := validatePublicRemoteImageURL(rawURL, s.allowLoopbackImageFetch); err != nil {
		return "", err
	}
	if _, err := parseStoryAnimationClip(rawURL); err != nil {
		return "", err
	}
	if _, _, err := storyAnimationToolPaths(rawURL); err != nil {
		return "", err
	}
	if _, err := s.verifyStorageWritable(); err != nil {
		return "", err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO story_animation_downloads
    (story_id, source_url, status, attempt_count, next_attempt_at, last_error, created_at, updated_at)
VALUES (?, ?, 'queued', 0, ?, '', ?, ?)
ON CONFLICT(story_id) DO UPDATE SET
    source_url = excluded.source_url,
    status = 'queued',
    attempt_count = 0,
    next_attempt_at = excluded.next_attempt_at,
    last_error = '',
    updated_at = excluded.updated_at
WHERE story_animation_downloads.source_url <> excluded.source_url
   OR story_animation_downloads.status = 'failed'
`, storyID, rawURL, now, now, now)
	if err != nil {
		return "", fmt.Errorf("queue story animation download: %w", err)
	}
	var status string
	if err := s.db.QueryRowContext(ctx, `SELECT status FROM story_animation_downloads WHERE story_id = ?`, storyID).Scan(&status); err != nil {
		return "", fmt.Errorf("read story animation download status: %w", err)
	}
	s.wakeStoryAnimationDownloadWorker()
	return status, nil
}

func (s *Server) wakeStoryAnimationDownloadWorker() {
	if s.storyAnimationWake == nil {
		return
	}
	select {
	case s.storyAnimationWake <- struct{}{}:
	default:
	}
}

// StartStoryAnimationDownloadWorker resumes durable jobs after restart and processes
// one animation at a time so a router is not saturated by concurrent FFmpeg tasks.
func (s *Server) StartStoryAnimationDownloadWorker(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE story_animation_downloads SET status = 'queued', updated_at = ? WHERE status = 'running'`, time.Now().UTC().Format(time.RFC3339)); err != nil {
		log.Printf("[story-animation] could not recover interrupted jobs: %v", err)
	}
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.storyAnimationWake:
			case <-ticker.C:
			}
			for ctx.Err() == nil && s.processNextStoryAnimationDownload(ctx) {
			}
		}
	}()
	s.wakeStoryAnimationDownloadWorker()
}

func (s *Server) processNextStoryAnimationDownload(ctx context.Context) bool {
	now := time.Now().UTC().Format(time.RFC3339)
	var job storyAnimationDownloadJob
	err := s.db.QueryRowContext(ctx, `
SELECT story_id, source_url
FROM story_animation_downloads
WHERE status = 'queued' AND next_attempt_at <= ?
ORDER BY created_at ASC
LIMIT 1
`, now).Scan(&job.StoryID, &job.SourceURL)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		log.Printf("[story-animation] read queue failed: %v", err)
		return false
	}
	result, err := s.db.ExecContext(ctx, `
UPDATE story_animation_downloads
SET status = 'running', attempt_count = attempt_count + 1, updated_at = ?
WHERE story_id = ? AND source_url = ? AND status = 'queued' AND next_attempt_at <= ?
`, now, job.StoryID, job.SourceURL, now)
	if err != nil {
		log.Printf("[story-animation] claim %s failed: %v", job.StoryID, err)
		return false
	}
	claimed, _ := result.RowsAffected()
	if claimed != 1 {
		return true
	}
	if err := s.db.QueryRowContext(ctx, `SELECT attempt_count FROM story_animation_downloads WHERE story_id = ? AND source_url = ?`, job.StoryID, job.SourceURL).Scan(&job.Attempts); err != nil {
		s.failStoryAnimationDownload(job, fmt.Errorf("read attempt count: %w", err))
		return true
	}

	downloadCtx, cancel := context.WithTimeout(ctx, storyAnimationDownloadTimeout)
	mediaURL, targetName, targetPath, downloadErr := s.downloadQueuedStoryAnimation(downloadCtx, job.StoryID, job.SourceURL)
	cancel()
	if downloadErr != nil {
		s.failStoryAnimationDownload(job, downloadErr)
		log.Printf("[story-animation] download for %s failed (attempt %d): %v", job.StoryID, job.Attempts, downloadErr)
		return true
	}
	if _, err := s.verifyStorageWritable(); err != nil {
		_ = os.Remove(targetPath)
		s.failStoryAnimationDownload(job, err)
		return true
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		_ = os.Remove(targetPath)
		s.failStoryAnimationDownload(job, err)
		return true
	}
	storyResult, err := tx.ExecContext(ctx, `
UPDATE stories SET animation_url = ?
WHERE id = ? AND EXISTS (
    SELECT 1 FROM story_animation_downloads
    WHERE story_id = ? AND source_url = ? AND status = 'running'
)
`, mediaURL, job.StoryID, job.StoryID, job.SourceURL)
	if err == nil {
		var rows int64
		rows, err = storyResult.RowsAffected()
		if err == nil && rows != 1 {
			err = errors.New("story animation job was superseded before completion")
		}
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `
UPDATE story_animation_downloads
SET status = 'succeeded', last_error = '', next_attempt_at = ?, updated_at = ?
WHERE story_id = ? AND source_url = ? AND status = 'running'
`, time.Now().UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339), job.StoryID, job.SourceURL)
	}
	if err == nil {
		err = tx.Commit()
	} else {
		_ = tx.Rollback()
	}
	if err != nil {
		_ = os.Remove(targetPath)
		s.failStoryAnimationDownload(job, err)
		return true
	}
	removeOtherRewardAnimations(filepath.Join(s.cfg.MediaDir(), "stories", job.StoryID), targetName)
	log.Printf("[story-animation] ready for story %s at %s", job.StoryID, mediaURL)
	return true
}

func (s *Server) failStoryAnimationDownload(job storyAnimationDownloadJob, cause error) {
	status := "queued"
	delay := storyAnimationRetryBase * time.Duration(1<<min(job.Attempts-1, 6))
	if job.Attempts >= storyAnimationMaxAttempts {
		status = "failed"
	}
	next := time.Now().UTC().Add(delay).Format(time.RFC3339)
	message := strings.TrimSpace(cause.Error())
	if len(message) > 500 {
		message = message[:500]
	}
	_, err := s.db.Exec(`
UPDATE story_animation_downloads
SET status = ?, last_error = ?, next_attempt_at = ?, updated_at = ?
WHERE story_id = ? AND source_url = ? AND status = 'running'
`, status, message, next, time.Now().UTC().Format(time.RFC3339), job.StoryID, job.SourceURL)
	if err != nil {
		log.Printf("[story-animation] could not update failed job %s: %v (original: %v)", job.StoryID, err, cause)
	}
}

func (s *Server) downloadQueuedStoryAnimation(ctx context.Context, storyID, rawURL string) (string, string, string, error) {
	clip, err := parseStoryAnimationClip(rawURL)
	if err != nil {
		return "", "", "", err
	}
	if clip != nil {
		return s.downloadClippedStoryAnimation(ctx, storyID, rawURL, *clip)
	}
	animationClient := s.newSSRFProtectedImageClient()
	animationClient.Timeout = storyAnimationDownloadTimeout
	mediaURL, targetName, targetPath := s.importGistStoryAnimation(ctx, animationClient, storyID, rawURL)
	if mediaURL == "" {
		return "", "", "", errors.New("remote animation could not be downloaded; it must be public HTTPS media no larger than 512 MiB")
	}
	return mediaURL, targetName, targetPath, nil
}

func (s *Server) downloadClippedStoryAnimation(ctx context.Context, storyID, rawURL string, clip storyAnimationClip) (string, string, string, error) {
	ffmpegPath, ffprobePath, err := storyAnimationToolPaths(rawURL)
	if err != nil {
		return "", "", "", err
	}
	if _, err := s.verifyStorageWritable(); err != nil {
		return "", "", "", err
	}
	storyDir := filepath.Join(s.cfg.MediaDir(), "stories", storyID)
	if err := os.MkdirAll(storyDir, 0o755); err != nil {
		return "", "", "", fmt.Errorf("create story media directory: %w", err)
	}
	if mediaURL, targetName, targetPath, handled, rangeErr := s.tryDownloadClippedStoryAnimationByRanges(ctx, storyID, rawURL, clip, ffmpegPath, ffprobePath, storyDir); handled {
		return mediaURL, targetName, targetPath, rangeErr
	}

	proxy, err := s.newStoryAnimationRangeProxy(ctx, rawURL)
	if err != nil {
		return "", "", "", err
	}
	defer proxy.Close()

	tmpFile, err := os.CreateTemp(storyDir, ".reward_clip_*.mp4")
	if err != nil {
		return "", "", "", fmt.Errorf("create temporary clip: %w", err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	clipCtx, cancel := context.WithCancel(ctx)
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(storyAnimationStorageCheckEvery)
		defer ticker.Stop()
		for {
			select {
			case <-clipCtx.Done():
				return
			case <-ticker.C:
				if _, checkErr := s.verifyStorageWritable(); checkErr != nil {
					log.Printf("[story-animation] stopping clip for %s: %v", storyID, checkErr)
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-monitorDone
	}()

	args := []string{
		"-hide_banner", "-nostdin", "-loglevel", "error", "-y",
		"-ss", strconv.FormatFloat(clip.Start, 'f', 3, 64),
		"-i", proxy.URL + "/source",
		"-t", strconv.FormatFloat(clip.Duration, 'f', 3, 64),
		"-map", "0:v:0", "-map", "0:a?", "-c", "copy",
		"-avoid_negative_ts", "make_zero", "-movflags", "+faststart",
		"-fs", strconv.FormatInt(storyAnimationMaxTransferBytes, 10),
		"-f", "mp4", tmpPath,
	}
	cmd := exec.CommandContext(clipCtx, ffmpegPath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		if clipCtx.Err() != nil {
			return "", "", "", fmt.Errorf("clipping stopped because storage became unavailable or the task was cancelled: %w", clipCtx.Err())
		}
		return "", "", "", fmt.Errorf("ffmpeg could not clip the remote MP4: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if _, err := s.verifyStorageWritable(); err != nil {
		return "", "", "", err
	}

	probe := exec.CommandContext(ctx, ffprobePath, "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", tmpPath)
	probeOutput, err := probe.Output()
	if err != nil {
		return "", "", "", fmt.Errorf("ffprobe could not verify the clipped MP4: %w", err)
	}
	actualDuration, err := strconv.ParseFloat(strings.TrimSpace(string(probeOutput)), 64)
	if err != nil || math.IsNaN(actualDuration) || math.IsInf(actualDuration, 0) {
		stat, statErr := os.Stat(tmpPath)
		fileSize := int64(-1)
		if statErr == nil {
			fileSize = stat.Size()
		}
		return "", "", "", fmt.Errorf("ffprobe returned an invalid clip duration %q for %d-byte output (stat error: %v; ffmpeg output: %s)", strings.TrimSpace(string(probeOutput)), fileSize, statErr, strings.TrimSpace(string(output)))
	}
	if actualDuration < clip.Duration-30 || actualDuration > clip.Duration+30 {
		return "", "", "", fmt.Errorf("clipped MP4 duration %.1fs does not match requested %.1fs segment", actualDuration, clip.Duration)
	}
	stat, err := os.Stat(tmpPath)
	if err != nil || stat.Size() < 512 || stat.Size() > storyAnimationMaxTransferBytes {
		return "", "", "", errors.New("clipped MP4 is empty or exceeds the 2 GiB safety limit")
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return "", "", "", err
	}
	targetName := newRewardAnimationFilename(".mp4")
	targetPath := filepath.Join(storyDir, targetName)
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return "", "", "", fmt.Errorf("publish clipped MP4: %w", err)
	}
	cleanup = false
	return fmt.Sprintf("/media/stories/%s/%s", storyID, targetName), targetName, targetPath, nil
}

func storyAnimationToolPaths(rawURL string) (string, string, error) {
	clip, err := parseStoryAnimationClip(rawURL)
	if err != nil || clip == nil {
		return "", "", err
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", "", errors.New("FFmpeg is required for time-clipped story animations; install ffmpeg on iStoreOS and ensure it is on PATH")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		return "", "", errors.New("ffprobe is required to verify clipped story animations; install the FFmpeg package on iStoreOS and ensure ffprobe is on PATH")
	}
	return ffmpegPath, ffprobePath, nil
}

type storyAnimationRangeProxy struct {
	client        *http.Client
	sourceURL     string
	totalSize     int64
	maxBytes      int64
	bytesReserved int64
	mu            sync.Mutex
}

func (s *Server) newStoryAnimationRangeProxy(ctx context.Context, rawURL string) (*httptest.Server, error) {
	sourceURL, err := storyAnimationUntrimmedSourceURL(rawURL)
	if err != nil {
		return nil, err
	}
	if _, err := validatePublicRemoteImageURL(sourceURL, s.allowLoopbackImageFetch); err != nil {
		return nil, err
	}
	client := s.newSSRFProtectedImageClient()
	client.Timeout = 0 // FFmpeg controls the request lifetime through the proxy request context.
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	probeReq, err := http.NewRequestWithContext(probeCtx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return nil, err
	}
	probeReq.Header.Set("Range", "bytes=0-0")
	probeReq.Header.Set("User-Agent", "Reader-story-animation/1.0")
	probeResp, err := client.Do(probeReq)
	if err != nil {
		return nil, fmt.Errorf("check remote byte-range support: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(probeResp.Body, 1))
	_ = probeResp.Body.Close()
	if probeResp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("remote MP4 does not support byte-range requests (HTTP %d); refusing to fetch the full source file", probeResp.StatusCode)
	}
	totalSize, err := parseContentRangeTotal(probeResp.Header.Get("Content-Range"))
	if err != nil || totalSize <= 1 {
		return nil, errors.New("remote MP4 did not report a valid Content-Range total")
	}
	maxBytes := storyAnimationMaxTransferBytes
	// Never permit a whole-source transfer: leave at least 10% of the remote
	// object unread, while also enforcing an absolute ceiling for router safety.
	if sourceBudget := totalSize / 10 * 9; sourceBudget < maxBytes {
		maxBytes = sourceBudget
	}
	if maxBytes < 1024*1024 {
		return nil, errors.New("remote MP4 is too small for a safe time-clipped download")
	}
	proxy := &storyAnimationRangeProxy{client: client, sourceURL: sourceURL, totalSize: totalSize, maxBytes: maxBytes}
	return httptest.NewServer(http.HandlerFunc(proxy.serveHTTP)), nil
}

func parseContentRangeTotal(value string) (int64, error) {
	_, totalPart, ok := strings.Cut(strings.TrimSpace(value), "/")
	if !ok || totalPart == "*" {
		return 0, errors.New("missing total in Content-Range")
	}
	return strconv.ParseInt(totalPart, 10, 64)
}

func validateStoryAnimationByteRange(value string) bool {
	if !strings.HasPrefix(strings.ToLower(value), "bytes=") || strings.Contains(value, ",") {
		return false
	}
	bounds := strings.SplitN(strings.TrimSpace(value[len("bytes="):]), "-", 2)
	if len(bounds) != 2 || bounds[0] == "" {
		return false
	}
	start, err := strconv.ParseInt(bounds[0], 10, 64)
	if err != nil || start < 0 {
		return false
	}
	if bounds[1] == "" {
		return true
	}
	end, err := strconv.ParseInt(bounds[1], 10, 64)
	return err == nil && end >= start
}

func parseStoryAnimationByteRange(value string) (int64, int64, bool, error) {
	if !validateStoryAnimationByteRange(value) {
		return 0, 0, false, errors.New("invalid byte range")
	}
	bounds := strings.SplitN(strings.TrimSpace(value[len("bytes="):]), "-", 2)
	start, err := strconv.ParseInt(bounds[0], 10, 64)
	if err != nil {
		return 0, 0, false, err
	}
	if bounds[1] == "" {
		return start, 0, false, nil
	}
	end, err := strconv.ParseInt(bounds[1], 10, 64)
	if err != nil {
		return 0, 0, false, err
	}
	return start, end, true, nil
}

func parseStoryAnimationContentRange(value string) (int64, int64, int64, error) {
	unit, rangePart, ok := strings.Cut(strings.TrimSpace(value), " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return 0, 0, 0, errors.New("invalid Content-Range unit")
	}
	span, totalPart, ok := strings.Cut(rangePart, "/")
	if !ok || totalPart == "*" {
		return 0, 0, 0, errors.New("missing Content-Range total")
	}
	startPart, endPart, ok := strings.Cut(span, "-")
	if !ok {
		return 0, 0, 0, errors.New("invalid Content-Range span")
	}
	start, startErr := strconv.ParseInt(startPart, 10, 64)
	end, endErr := strconv.ParseInt(endPart, 10, 64)
	total, totalErr := strconv.ParseInt(totalPart, 10, 64)
	if startErr != nil || endErr != nil || totalErr != nil || start < 0 || end < start || total <= end {
		return 0, 0, 0, errors.New("invalid Content-Range values")
	}
	return start, end, total, nil
}

func (p *storyAnimationRangeProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/source" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		http.NotFound(w, r)
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), r.Method, p.sourceURL, nil)
	if err != nil {
		http.Error(w, "invalid source URL", http.StatusBadGateway)
		return
	}
	request.Header.Set("User-Agent", "Reader-story-animation/1.0")
	expectedStart, expectedEnd := int64(-1), int64(-1)
	reservedBytes := int64(0)
	if r.Method == http.MethodGet {
		start, requestedEnd, hasEnd, rangeErr := parseStoryAnimationByteRange(r.Header.Get("Range"))
		if rangeErr != nil || start >= p.totalSize {
			http.Error(w, "a valid single byte range is required", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		p.mu.Lock()
		remaining := p.maxBytes - p.bytesReserved
		if remaining <= 0 {
			p.mu.Unlock()
			http.Error(w, "clipped download exceeded its source-transfer safety limit", http.StatusBadGateway)
			return
		}
		end := p.totalSize - 1
		if hasEnd && requestedEnd < end {
			end = requestedEnd
		}
		maxInt64 := int64(^uint64(0) >> 1)
		maxRangeEnd := maxInt64
		if storyAnimationMaxRangeBytes-1 <= maxInt64-start {
			maxRangeEnd = start + storyAnimationMaxRangeBytes - 1
		}
		if end > maxRangeEnd {
			end = maxRangeEnd
		}
		maxEnd := maxInt64
		if remaining-1 <= maxInt64-start {
			maxEnd = start + remaining - 1
		}
		if end > maxEnd {
			end = maxEnd
		}
		if end < start {
			p.mu.Unlock()
			http.Error(w, "byte range exceeds the remaining transfer budget", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		expectedStart, expectedEnd = start, end
		reservedBytes = end - start + 1
		p.bytesReserved += reservedBytes
		p.mu.Unlock()
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		request.Header.Set("Accept-Encoding", "identity")
	}
	releaseReservation := func() {
		if reservedBytes == 0 {
			return
		}
		p.mu.Lock()
		p.bytesReserved -= reservedBytes
		p.mu.Unlock()
		reservedBytes = 0
	}
	remote, err := p.client.Do(request)
	if err != nil {
		releaseReservation()
		http.Error(w, "remote range request failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = remote.Body.Close() }()
	if r.Method == http.MethodGet && remote.StatusCode != http.StatusPartialContent {
		releaseReservation()
		http.Error(w, "remote server ignored the byte range; full-source downloads are disabled", http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodGet && remote.ContentLength <= 0 {
		releaseReservation()
		http.Error(w, "remote range response has unknown length", http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodGet {
		start, end, total, rangeErr := parseStoryAnimationContentRange(remote.Header.Get("Content-Range"))
		if rangeErr != nil || total != p.totalSize || start != expectedStart || end > expectedEnd || remote.ContentLength != end-start+1 {
			releaseReservation()
			http.Error(w, "remote range response did not match the requested bounded interval", http.StatusBadGateway)
			return
		}
		if remote.ContentLength < reservedBytes {
			p.mu.Lock()
			p.bytesReserved -= reservedBytes - remote.ContentLength
			p.mu.Unlock()
			reservedBytes = remote.ContentLength
		}
	}
	for _, key := range []string{"Accept-Ranges", "Content-Range", "Content-Length", "Content-Type", "ETag", "Last-Modified"} {
		if value := remote.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.WriteHeader(remote.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	if _, copyErr := io.CopyN(w, remote.Body, remote.ContentLength); copyErr != nil && r.Context().Err() == nil {
		log.Printf("[story-animation] proxy stream ended early: %v", copyErr)
	}
}
