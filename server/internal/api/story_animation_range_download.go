package api

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const storyAnimationPretrimmedDurationTolerance = 2.0

// tryDownloadClippedStoryAnimationByRanges downloads a bounded source object
// completely with verified HTTP byte ranges before asking ffmpeg to inspect it.
// This avoids exposing a short proxy response as EOF to ffmpeg. If the source
// URL already yields the requested segment (as Archive.org does for start/end),
// the verified source file is published directly; otherwise it is clipped
// locally. Large sources stay on the existing bounded FFmpeg proxy path.
func (s *Server) tryDownloadClippedStoryAnimationByRanges(
	ctx context.Context,
	storyID, rawURL string,
	clip storyAnimationClip,
	ffmpegPath, ffprobePath, storyDir string,
) (mediaURL, targetName, targetPath string, handled bool, err error) {
	if _, err := validatePublicRemoteImageURL(rawURL, s.allowLoopbackImageFetch); err != nil {
		return "", "", "", true, err
	}

	client := s.newSSRFProtectedImageClient()
	client.Timeout = 0
	totalSize, supportsRanges, err := probeStoryAnimationRangeSource(ctx, client, rawURL)
	if err != nil {
		return "", "", "", true, err
	}
	if !supportsRanges || totalSize > storyAnimationMaxTransferBytes {
		return "", "", "", false, nil
	}
	untrimmedURL, err := storyAnimationUntrimmedSourceURL(rawURL)
	if err != nil {
		return "", "", "", true, err
	}
	untrimmedSize, untrimmedSupportsRanges, err := probeStoryAnimationRangeSource(ctx, client, untrimmedURL)
	if err != nil {
		return "", "", "", true, err
	}
	if !untrimmedSupportsRanges || totalSize >= untrimmedSize/10*9 {
		return "", "", "", false, nil
	}
	if totalSize < 512 {
		return "", "", "", true, fmt.Errorf("remote MP4 is too small to be valid: %d bytes", totalSize)
	}

	sourceFile, err := os.CreateTemp(storyDir, ".reward_source_*.mp4")
	if err != nil {
		return "", "", "", true, fmt.Errorf("create temporary source file: %w", err)
	}
	sourcePath := sourceFile.Name()
	keepSource := false
	defer func() {
		_ = sourceFile.Close()
		if !keepSource {
			_ = os.Remove(sourcePath)
		}
	}()
	if err := sourceFile.Truncate(totalSize); err != nil {
		return "", "", "", true, fmt.Errorf("size temporary source file: %w", err)
	}

	for start := int64(0); start < totalSize; {
		if _, err := s.verifyStorageWritable(); err != nil {
			return "", "", "", true, err
		}
		end := start + storyAnimationMaxRangeBytes - 1
		if end >= totalSize {
			end = totalSize - 1
		}
		if err := downloadStoryAnimationRangeChunk(ctx, client, rawURL, sourceFile, start, end, totalSize); err != nil {
			return "", "", "", true, err
		}
		start = end + 1
	}
	if err := sourceFile.Sync(); err != nil {
		return "", "", "", true, fmt.Errorf("sync downloaded source file: %w", err)
	}
	if err := sourceFile.Close(); err != nil {
		return "", "", "", true, fmt.Errorf("close downloaded source file: %w", err)
	}

	sourceDuration, err := probeStoryAnimationFileDuration(ctx, ffprobePath, sourcePath)
	if err != nil {
		return "", "", "", true, err
	}
	candidatePath := sourcePath
	candidateCleanup := false
	defer func() {
		if candidateCleanup {
			_ = os.Remove(candidatePath)
		}
	}()
	if math.Abs(sourceDuration-clip.Duration) > storyAnimationPretrimmedDurationTolerance {
		candidateFile, createErr := os.CreateTemp(storyDir, ".reward_clip_*.mp4")
		if createErr != nil {
			return "", "", "", true, fmt.Errorf("create temporary clipped MP4: %w", createErr)
		}
		candidatePath = candidateFile.Name()
		candidateCleanup = true
		if closeErr := candidateFile.Close(); closeErr != nil {
			return "", "", "", true, closeErr
		}
		args := []string{
			"-hide_banner", "-nostdin", "-loglevel", "error", "-y",
			"-ss", strconv.FormatFloat(clip.Start, 'f', 3, 64),
			"-i", sourcePath,
			"-t", strconv.FormatFloat(clip.Duration, 'f', 3, 64),
			"-map", "0:v:0", "-map", "0:a?", "-c", "copy",
			"-avoid_negative_ts", "make_zero", "-movflags", "+faststart",
			"-fs", strconv.FormatInt(storyAnimationMaxTransferBytes, 10),
			"-f", "mp4", candidatePath,
		}
		cmd := exec.CommandContext(ctx, ffmpegPath, args...)
		output, runErr := cmd.CombinedOutput()
		if runErr != nil {
			return "", "", "", true, fmt.Errorf("ffmpeg could not clip the downloaded MP4: %w: %s", runErr, strings.TrimSpace(string(output)))
		}
	}

	if _, err := s.verifyStorageWritable(); err != nil {
		return "", "", "", true, err
	}
	actualDuration := sourceDuration
	if candidatePath != sourcePath {
		actualDuration, err = probeStoryAnimationFileDuration(ctx, ffprobePath, candidatePath)
		if err != nil {
			return "", "", "", true, err
		}
	}
	if actualDuration < clip.Duration-30 || actualDuration > clip.Duration+30 {
		return "", "", "", true, fmt.Errorf("downloaded MP4 duration %.1fs does not match requested %.1fs segment", actualDuration, clip.Duration)
	}
	stat, err := os.Stat(candidatePath)
	if err != nil || stat.Size() < 512 || stat.Size() > storyAnimationMaxTransferBytes {
		return "", "", "", true, fmt.Errorf("downloaded MP4 is empty or exceeds the 768 MiB safety limit (stat error: %v)", err)
	}
	if err := os.Chmod(candidatePath, 0o644); err != nil {
		return "", "", "", true, err
	}
	targetName = newRewardAnimationFilename(".mp4")
	targetPath = filepath.Join(storyDir, targetName)
	if err := os.Rename(candidatePath, targetPath); err != nil {
		return "", "", "", true, fmt.Errorf("publish downloaded MP4: %w", err)
	}
	if candidatePath == sourcePath {
		keepSource = true
	} else {
		candidateCleanup = false
	}
	return fmt.Sprintf("/media/stories/%s/%s", storyID, targetName), targetName, targetPath, true, nil
}

func probeStoryAnimationRangeSource(ctx context.Context, client *http.Client, rawURL string) (int64, bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(probeCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, false, err
	}
	request.Header.Set("Range", "bytes=0-0")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("User-Agent", "Reader-story-animation/1.0")
	response, err := client.Do(request)
	if err != nil {
		return 0, false, fmt.Errorf("probe remote MP4 byte ranges: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusPartialContent {
		return 0, false, nil
	}
	start, end, total, err := parseStoryAnimationContentRange(response.Header.Get("Content-Range"))
	if err != nil || start != 0 || end != 0 || (response.ContentLength >= 0 && response.ContentLength != 1) {
		return 0, false, fmt.Errorf("remote MP4 returned an invalid one-byte range probe: %q", response.Header.Get("Content-Range"))
	}
	read, err := io.CopyN(io.Discard, response.Body, 1)
	if err != nil {
		return 0, false, fmt.Errorf("read remote MP4 range probe: %w", err)
	}
	if read != 1 {
		return 0, false, fmt.Errorf("remote MP4 range probe yielded %d bytes, expected 1", read)
	}
	return total, true, nil
}

func downloadStoryAnimationRangeChunk(ctx context.Context, client *http.Client, rawURL string, destination *os.File, start, end, total int64) error {
	expectedLength := end - start + 1
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		rangeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		request, err := http.NewRequestWithContext(rangeCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			return err
		}
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		request.Header.Set("Accept-Encoding", "identity")
		request.Header.Set("User-Agent", "Reader-story-animation/1.0")
		response, requestErr := client.Do(request)
		if requestErr != nil {
			lastErr = requestErr
		} else {
			if response.StatusCode != http.StatusPartialContent {
				lastErr = fmt.Errorf("range %d-%d returned HTTP %d, expected 206", start, end, response.StatusCode)
			} else {
				gotStart, gotEnd, gotTotal, rangeErr := parseStoryAnimationContentRange(response.Header.Get("Content-Range"))
				if rangeErr != nil || gotStart != start || gotEnd != end || gotTotal != total {
					lastErr = fmt.Errorf("range %d-%d returned mismatched Content-Range %q", start, end, response.Header.Get("Content-Range"))
					_ = response.Body.Close()
					cancel()
					return lastErr
				}
				if response.ContentLength >= 0 && response.ContentLength != expectedLength {
					lastErr = fmt.Errorf("range %d-%d declared %d bytes, expected %d", start, end, response.ContentLength, expectedLength)
					_ = response.Body.Close()
					cancel()
					return lastErr
				}
				writer := &storyAnimationRangeWriter{file: destination, offset: start}
				written, copyErr := io.CopyN(writer, response.Body, expectedLength)
				_ = response.Body.Close()
				if copyErr == nil && written == expectedLength {
					cancel()
					return nil
				}
				lastErr = fmt.Errorf("read range %d-%d: received %d of %d bytes: %w", start, end, written, expectedLength, copyErr)
			}
			_ = response.Body.Close()
		}
		cancel()
		if attempt == 3 {
			break
		}
		delay := time.Duration(attempt) * 250 * time.Millisecond
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("download source range %d-%d failed after retries: %w", start, end, lastErr)
}

type storyAnimationRangeWriter struct {
	file   *os.File
	offset int64
}

func (w *storyAnimationRangeWriter) Write(p []byte) (int, error) {
	n, err := w.file.WriteAt(p, w.offset)
	w.offset += int64(n)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func probeStoryAnimationFileDuration(ctx context.Context, ffprobePath, filePath string) (float64, error) {
	probe := exec.CommandContext(ctx, ffprobePath, "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", filePath)
	output, err := probe.Output()
	if err != nil {
		return 0, fmt.Errorf("ffprobe could not verify MP4 duration: %w", err)
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(output)), 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration <= 0 {
		return 0, fmt.Errorf("ffprobe returned an invalid MP4 duration %q", strings.TrimSpace(string(output)))
	}
	return duration, nil
}
