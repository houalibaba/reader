export interface YouTubeSegment {
  videoId: string;
  startSeconds: number;
  endSeconds: number | null;
}

export interface YouTubePlayerLike {
  pauseVideo(): void;
  getCurrentTime(): number;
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

/** 用 YouTube IFrame API 的对象语法加载指定起止秒数；后续不能再调用 seekTo。 */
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
 * 监控带 start/end 的 YouTube iframe；片段由 loadYouTubeSegment 加载，轮询作为兜底。
 * 这里刻意不调用 seekTo：YouTube 文档说明 seekTo 会使已设置的 endSeconds 失效。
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
  if (segment.endSeconds === null) return () => undefined;

  let finished = false;
  const endSeconds = segment.endSeconds;
  const interval = scheduler.setInterval(() => {
    if (finished) return;

    const currentTime = player.getCurrentTime();
    // getCurrentTime may be temporarily non-finite while the iframe is initializing.
    if (!Number.isFinite(currentTime) || currentTime < endSeconds) return;

    finished = true;
    scheduler.clearInterval(interval);
    player.pauseVideo();
    onEnded();
  }, 100);

  return () => {
    if (!finished) {
      finished = true;
      scheduler.clearInterval(interval);
    }
  };
}
