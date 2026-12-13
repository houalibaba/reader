import { useEffect, useRef, useState } from 'preact/hooks';
import {
  getYouTubeSegment,
  loadYouTubeSegment,
  monitorYouTubeSegmentPlayback,
  YouTubePlayerLike,
  YouTubeSegmentLoader
} from '../utils/youtubeSegment';
import {
  formatYouTubeDiagnostics,
  initialYouTubeDiagnostics,
  isYouTubeDiagnosticsEnabled,
  labelYouTubePlayerState
} from '../utils/youtubeDiagnostics';
import type { YouTubeDiagnosticSnapshot } from '../utils/youtubeDiagnostics';

interface YouTubeApiPlayer extends YouTubePlayerLike, YouTubeSegmentLoader {
  destroy(): void;
}

interface YouTubeIframeApi {
  Player: new (
    iframe: HTMLIFrameElement,
    options: {
      events: {
        onReady: (event: { target: YouTubeApiPlayer }) => void;
        onError: (event: { data: number }) => void;
        onStateChange: (event: { data: number }) => void;
      };
    }
  ) => YouTubeApiPlayer;
}

declare global {
  interface Window {
    YT?: YouTubeIframeApi;
    onYouTubeIframeAPIReady?: () => void;
  }
}

let apiPromise: Promise<YouTubeIframeApi> | null = null;

function loadYouTubeIframeApi(onScriptLoaded?: () => void): Promise<YouTubeIframeApi> {
  if (window.YT?.Player) return Promise.resolve(window.YT);
  if (apiPromise) return apiPromise;

  apiPromise = new Promise<YouTubeIframeApi>((resolve, reject) => {
    const previousReadyCallback = window.onYouTubeIframeAPIReady;
    window.onYouTubeIframeAPIReady = () => {
      previousReadyCallback?.();
      if (window.YT?.Player) {
        resolve(window.YT);
      } else {
        apiPromise = null;
        reject(new Error('YouTube IFrame Player API did not initialize'));
      }
    };

    let script = document.querySelector<HTMLScriptElement>('script[src="https://www.youtube.com/iframe_api"]');
    if (!script) {
      script = document.createElement('script');
      script.src = 'https://www.youtube.com/iframe_api';
      script.async = true;
    }
    if (onScriptLoaded) script.addEventListener('load', onScriptLoaded, { once: true });
    script.addEventListener('error', () => {
      apiPromise = null;
      reject(new Error('Unable to load YouTube IFrame Player API'));
    }, { once: true });
    if (!script.isConnected) document.head.appendChild(script);
  });

  return apiPromise;
}

interface YouTubeSegmentPlayerProps {
  src: string;
  title: string;
  className: string;
  onPlaybackStateChange?: (playing: boolean) => void;
  onPlaybackEnded?: () => void;
}

function describeError(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

export function YouTubeSegmentPlayer({ src, title, className, onPlaybackStateChange, onPlaybackEnded }: YouTubeSegmentPlayerProps) {
  const iframeRef = useRef<HTMLIFrameElement | null>(null);
  const segment = getYouTubeSegment(src);
  const diagnosticsEnabled = typeof window !== 'undefined' && isYouTubeDiagnosticsEnabled(window.location.search);
  const [diagnostics, setDiagnostics] = useState<YouTubeDiagnosticSnapshot>({ ...initialYouTubeDiagnostics });
  const onPlaybackStateChangeRef = useRef(onPlaybackStateChange);
  const onPlaybackEndedRef = useRef(onPlaybackEnded);
  onPlaybackStateChangeRef.current = onPlaybackStateChange;
  onPlaybackEndedRef.current = onPlaybackEnded;

  useEffect(() => {
    let disposed = false;
    let player: YouTubeApiPlayer | null = null;
    let stopPlayback: (() => void) | null = null;
    let diagnosticsTimer: number | null = null;

    if (!segment || !iframeRef.current) {
      if (diagnosticsEnabled) {
        setDiagnostics({
          ...initialYouTubeDiagnostics,
          lastEvent: !segment ? 'Could not parse a YouTube embed URL' : 'Iframe element unavailable',
          error: !segment ? 'YouTube clip URL was not recognized' : null
        });
      }
      return undefined;
    }

    if (diagnosticsEnabled) {
      setDiagnostics({
        ...initialYouTubeDiagnostics,
        scriptStatus: 'loading',
        apiStatus: 'waiting for ready callback',
        playerStatus: 'waiting for onReady',
        lastEvent: 'IFrame API script requested'
      });
    }

    void loadYouTubeIframeApi(diagnosticsEnabled ? () => {
      if (disposed) return;
      setDiagnostics((previous) => ({
        ...previous,
        scriptStatus: 'loaded',
        lastEvent: 'IFrame API script load event'
      }));
    } : undefined)
      .then((api) => {
        if (disposed || !iframeRef.current) return;
        if (diagnosticsEnabled) {
          setDiagnostics((previous) => ({
            ...previous,
            scriptStatus: 'loaded',
            apiStatus: 'ready',
            playerStatus: 'waiting for onReady',
            lastEvent: 'IFrame API ready; creating player',
            error: null
          }));
        }

        try {
          player = new api.Player(iframeRef.current, {
            events: {
              onReady: (event) => {
                if (disposed) return;
                if (diagnosticsEnabled) {
                  setDiagnostics((previous) => ({
                    ...previous,
                    playerStatus: 'ready',
                    lastEvent: 'onReady received',
                    error: null
                  }));
                }

                const hasClipBoundary = segment.startSeconds > 0 || segment.endSeconds !== null;
                try {
                  loadYouTubeSegment(event.target, segment);
                  if (diagnosticsEnabled) {
                    setDiagnostics((previous) => ({
                      ...previous,
                      loadCallStatus: hasClipBoundary ? 'invoked' : 'not needed (no custom bounds)',
                      lastEvent: hasClipBoundary ? 'loadVideoById returned' : 'Player ready; no custom bounds'
                    }));
                  }
                } catch (error) {
                  if (!diagnosticsEnabled) throw error;
                  setDiagnostics((previous) => ({
                    ...previous,
                    loadCallStatus: 'threw',
                    lastEvent: 'loadVideoById threw',
                    error: describeError(error)
                  }));
                }

                stopPlayback = monitorYouTubeSegmentPlayback(event.target, segment, () => onPlaybackEndedRef.current?.());
                if (diagnosticsEnabled) {
                  diagnosticsTimer = window.setInterval(() => {
                    let currentSeconds: number | null = null;
                    try {
                      const currentTime = event.target.getCurrentTime();
                      if (Number.isFinite(currentTime)) {
                        currentSeconds = Math.round(currentTime * 10) / 10;
                      }
                    } catch {
                      // Keep the diagnostic time unavailable if the API does not expose it.
                    }
                    setDiagnostics((previous) => ({ ...previous, currentSeconds }));
                  }, 500);
                }
              },
              onError: (event) => {
                if (disposed || !diagnosticsEnabled) return;
                setDiagnostics((previous) => ({
                  ...previous,
                  playerStatus: 'error',
                  lastEvent: 'YouTube onError',
                  error: `YouTube player error code ${event.data}`
                }));
              },
              onStateChange: (event) => {
                if (disposed) return;
                onPlaybackStateChangeRef.current?.(event.data === 1);
                if (event.data === 0) onPlaybackEndedRef.current?.();
                if (!diagnosticsEnabled) return;
                const playerState = labelYouTubePlayerState(event.data);
                setDiagnostics((previous) => ({
                  ...previous,
                  playerState,
                  lastEvent: `onStateChange: ${playerState}`
                }));
              }
            }
          });
        } catch (error) {
          if (!diagnosticsEnabled) throw error;
          setDiagnostics((previous) => ({
            ...previous,
            playerStatus: 'constructor error',
            lastEvent: 'YT.Player constructor threw',
            error: describeError(error)
          }));
        }
      })
      .catch((error: unknown) => {
        if (!diagnosticsEnabled || disposed) return;
        setDiagnostics((previous) => ({
          ...previous,
          apiStatus: 'error',
          scriptStatus: describeError(error).includes('Unable to load') ? 'error' : previous.scriptStatus,
          playerStatus: 'not ready',
          lastEvent: 'IFrame API load or initialization rejected',
          error: describeError(error)
        }));
      });

    return () => {
      disposed = true;
      stopPlayback?.();
      if (diagnosticsTimer !== null) window.clearInterval(diagnosticsTimer);
      player?.destroy();
    };
  }, [src, segment?.startSeconds, segment?.endSeconds, diagnosticsEnabled]);

  const diagnosticsReport = diagnosticsEnabled
    ? formatYouTubeDiagnostics(diagnostics, segment)
    : '';

  return (
    <>
      <iframe
        ref={iframeRef}
        title={title}
        src={src}
        class={className}
        allow="autoplay; encrypted-media; picture-in-picture; web-share"
        referrerPolicy="strict-origin-when-cross-origin"
        allowFullScreen
      />
      {diagnosticsEnabled && (
        <div
          aria-live="polite"
          style={{
            display: 'block',
            width: '100%',
            marginTop: '8px',
            color: '#f9fafb',
            fontSize: '12px'
          }}
        >
          <div style={{ marginBottom: '4px' }}>YouTube diagnostics — select and copy this report</div>
          <textarea
            aria-label="YouTube playback diagnostics report"
            readOnly
            rows={8}
            value={diagnosticsReport}
            onFocus={(event) => event.currentTarget.select()}
            style={{
              display: 'block',
              width: '100%',
              boxSizing: 'border-box',
              padding: '8px',
              border: '1px solid #64748b',
              borderRadius: '6px',
              background: '#111827',
              color: '#f9fafb',
              fontFamily: 'monospace',
              fontSize: '11px',
              lineHeight: 1.35,
              whiteSpace: 'pre',
              resize: 'vertical'
            }}
          />
        </div>
      )}
    </>
  );
}
