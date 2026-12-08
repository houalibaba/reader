import type { YouTubeSegment } from './youtubeSegment';

export interface YouTubeDiagnosticSnapshot {
  scriptStatus: string;
  apiStatus: string;
  playerStatus: string;
  playerState: string;
  loadCallStatus: string;
  currentSeconds: number | null;
  lastEvent: string;
  error: string | null;
}

export const initialYouTubeDiagnostics: YouTubeDiagnosticSnapshot = {
  scriptStatus: 'not requested',
  apiStatus: 'not ready',
  playerStatus: 'not started',
  playerState: 'unknown',
  loadCallStatus: 'not attempted',
  currentSeconds: null,
  lastEvent: 'waiting for player initialization',
  error: null
};

export function isYouTubeDiagnosticsEnabled(search: string): boolean {
  return new URLSearchParams(search).get('youtubeDiag') === '1';
}

function formatClipTime(seconds: number): string {
  const wholeSeconds = Math.floor(seconds);
  const minutes = Math.floor(wholeSeconds / 60);
  const remainder = String(wholeSeconds % 60).padStart(2, '0');
  return `${minutes}:${remainder}`;
}

function formatCurrentTime(seconds: number | null): string {
  if (seconds === null || !Number.isFinite(seconds) || seconds < 0) return 'unavailable';
  const minutes = Math.floor(seconds / 60);
  const remainder = (seconds % 60).toFixed(1).padStart(4, '0');
  return `${minutes}:${remainder} (${seconds.toFixed(1)} s)`;
}

export function labelYouTubePlayerState(state: number): string {
  const labels: Record<number, string> = {
    [-1]: 'unstarted',
    0: 'ended',
    1: 'playing',
    2: 'paused',
    3: 'buffering',
    5: 'cued'
  };
  return labels[state] ?? `unknown (${state})`;
}

export function formatYouTubeDiagnostics(
  snapshot: YouTubeDiagnosticSnapshot,
  segment: YouTubeSegment | null
): string {
  const clip = segment
    ? `${segment.videoId} ${formatClipTime(segment.startSeconds)} (${segment.startSeconds}s)–${segment.endSeconds === null
      ? 'end not set'
      : `${formatClipTime(segment.endSeconds)} (${segment.endSeconds}s)`}`
    : 'not parsed';

  return [
    'YouTube player diagnostics (copy or screenshot this box)',
    `IFrame API script: ${snapshot.scriptStatus}`,
    `IFrame API ready: ${snapshot.apiStatus}`,
    `Player onReady: ${snapshot.playerStatus}`,
    `Player state: ${snapshot.playerState}`,
    `Requested clip: ${clip}`,
    `loadVideoById: ${snapshot.loadCallStatus}`,
    `Current playback: ${formatCurrentTime(snapshot.currentSeconds)}`,
    `Last event: ${snapshot.lastEvent}`,
    `Error: ${snapshot.error ?? 'none'}`
  ].join('\n');
}
