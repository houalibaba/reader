export interface YouTubeSegment {
  videoId: string;
  startSeconds: number;
  endSeconds: number | null;
}

export interface YouTubePlayerLike {
  pauseVideo(): void;
  getCurrentTime(): number;
  getPlayerState(): number;
  seekTo(seconds: number, allowSeekAhead?: boolean): void;
}

export interface IntervalScheduler {
  setInterval(callback: () => void, delayMs: number): unknown;
  clearInterval(handle: unknown): void;
}

export interface YouTubeLoadVideoOptions {
  videoId: string;
  startSeconds: number;
  endSeconds?: number;
}

export interface YouTubeSegmentLoader {
  loadVideoById(options: YouTubeLoadVideoOptions): void;
}

function parseSeconds(value: string | null): number | null {
  if (value === null || !/^\d+$/.test(value)) return null;
  const seconds = Number(value);
  return Number.isSafeInteger(seconds) ? seconds : null;
}

/** 用 YouTube IFrame API 的对象语法加载指定起止秒数。 */
export function loadYouTubeSegment(player: YouTubeSegmentLoader, segment: YouTubeSegment): void {
  if (segment.startSeconds === 0 && segment.endSeconds === null) return;

  const options: YouTubeLoadVideoOptions = {
    videoId: segment.videoId,
    startSeconds: segment.startSeconds
  };
  if (segment.endSeconds !== null) {
    options.endSeconds = segment.endSeconds;
  }
  player.loadVideoById(options);
}

/** 从 YouTube 嵌入 URL 读取片段起止秒数；没有 end 时返回不设结束点的片段。 */
export function getYouTubeSegment(url: string): YouTubeSegment | null {
  let parsed: URL;
  try {
    parsed = new URL(url);
  } catch {
    return null;
  }

  if (
    parsed.protocol !== 'https:' ||
    !['youtube-nocookie.com', 'www.youtube-nocookie.com'].includes(parsed.hostname.toLowerCase()) ||
    !/^\/embed\/[A-Za-z0-9_-]{11}$/.test(parsed.pathname)
  ) {
    return null;
  }

  const startValue = parsed.searchParams.get('start');
  const endValue = parsed.searchParams.get('end');
  const startSeconds = startValue === null ? 0 : parseSeconds(startValue);
  const requestedEnd = parseSeconds(endValue);
  const endSeconds = requestedEnd !== null && requestedEnd > (startSeconds ?? 0) ? requestedEnd : null;

  return {
    videoId: parsed.pathname.slice('/embed/'.length),
    startSeconds: startSeconds ?? 0,
    endSeconds
  };
}

/**
 * Best-effort guard for the configured clip range. The IFrame API has no seek lock,
 * and any seekTo call cancels its native endSeconds setting, so this monitor stays
 * active for the player's lifetime and clamps out-of-range seeks itself.
 */
export function monitorYouTubeSegmentPlayback(
  player: YouTubePlayerLike,
  segment: YouTubeSegment,
  onEnded: () => void = () => undefined,
  scheduler: IntervalScheduler = {
    setInterval: (callback, delayMs) => globalThis.setInterval(callback, delayMs),
    clearInterval: (handle) => globalThis.clearInterval(handle as ReturnType<typeof setInterval>)
  }
): () => void {
  if (segment.startSeconds === 0 && segment.endSeconds === null) return () => undefined;

  type Boundary = 'start' | 'end';
  let disposed = false;
  let rangeActive = segment.startSeconds === 0;
  let endedNotified = false;
  let pendingClamp: { boundary: Boundary; pollsUntilRetry: number } | null = null;

  const clampTo = (boundary: Boundary, targetSeconds: number) => {
    if (pendingClamp?.boundary === boundary) {
      pendingClamp.pollsUntilRetry -= 1;
      if (pendingClamp.pollsUntilRetry > 0) return;
    }

    player.seekTo(targetSeconds, true);
    pendingClamp = { boundary, pollsUntilRetry: 5 };
  };

  const interval = scheduler.setInterval(() => {
    if (disposed) return;

    const currentTime = player.getCurrentTime();
    // getCurrentTime may be temporarily non-finite while the iframe is initializing.
    if (!Number.isFinite(currentTime)) return;

    if (!rangeActive) {
      // Wait until the requested start has loaded or playback actually begins; do not
      // race the asynchronous loadVideoById call with an eager seek from time zero.
      if (currentTime >= segment.startSeconds || player.getPlayerState() === 1) {
        rangeActive = true;
      } else {
        return;
      }
    }

    if (currentTime < segment.startSeconds) {
      clampTo('start', segment.startSeconds);
      endedNotified = false;
      return;
    }

    if (segment.endSeconds !== null && currentTime >= segment.endSeconds) {
      const playerState = player.getPlayerState();
      if (currentTime > segment.endSeconds || playerState === 1 || playerState === 3) {
        player.pauseVideo();
      }
      if (!endedNotified) {
        endedNotified = true;
        onEnded();
      }
      if (currentTime > segment.endSeconds) {
        clampTo('end', segment.endSeconds);
      } else if (pendingClamp?.boundary === 'end') {
        pendingClamp = null;
      }
      return;
    }

    pendingClamp = null;
    endedNotified = false;
  }, 100);

  return () => {
    if (disposed) return;
    disposed = true;
    scheduler.clearInterval(interval);
  };
}
