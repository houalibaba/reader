export interface YouTubeSegment {
  startSeconds: number;
  endSeconds: number | null;
}

export interface YouTubePlayerLike {
  seekTo(seconds: number, allowSeekAhead: boolean): void;
  playVideo(): void;
  pauseVideo(): void;
  getCurrentTime(): number;
}

export interface IntervalScheduler {
  setInterval(callback: () => void, delayMs: number): unknown;
  clearInterval(handle: unknown): void;
}

function parseSeconds(value: string | null): number | null {
  if (value === null || !/^\d+$/.test(value)) return null;
  const seconds = Number(value);
  return Number.isSafeInteger(seconds) ? seconds : null;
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
    startSeconds: startSeconds ?? 0,
    endSeconds
  };
}

/**
 * 用 YouTube IFrame Player API 明确定位起点，并轮询到设定终点后暂停、钉在终点。
 * 轮询而非只依赖 embed 的 end 参数，避免长视频继续播放超过配置片段。
 */
export function startYouTubeSegmentPlayback(
  player: YouTubePlayerLike,
  segment: YouTubeSegment,
  onEnded: () => void = () => undefined,
  scheduler: IntervalScheduler = {
    setInterval: (callback, delayMs) => globalThis.setInterval(callback, delayMs),
    clearInterval: (handle) => globalThis.clearInterval(handle as ReturnType<typeof setInterval>)
  }
): () => void {
  player.seekTo(segment.startSeconds, true);
  player.playVideo();

  if (segment.endSeconds === null) return () => undefined;

  let finished = false;
  const interval = scheduler.setInterval(() => {
    if (finished || player.getCurrentTime() < segment.endSeconds!) return;
    finished = true;
    scheduler.clearInterval(interval);
    player.pauseVideo();
    player.seekTo(segment.endSeconds!, true);
    onEnded();
  }, 100);

  return () => {
    if (!finished) {
      finished = true;
      scheduler.clearInterval(interval);
    }
  };
}
