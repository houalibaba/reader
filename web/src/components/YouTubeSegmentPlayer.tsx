import { useEffect, useRef } from 'preact/hooks';
import {
  getYouTubeSegment,
  loadYouTubeSegment,
  monitorYouTubeSegmentPlayback,
  YouTubePlayerLike,
  YouTubeSegmentLoader
} from '../utils/youtubeSegment';

interface YouTubeApiPlayer extends YouTubePlayerLike, YouTubeSegmentLoader {
  destroy(): void;
}

interface YouTubeIframeApi {
  Player: new (
    iframe: HTMLIFrameElement,
    options: {
      events: {
        onReady: (event: { target: YouTubeApiPlayer }) => void;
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

function loadYouTubeIframeApi(): Promise<YouTubeIframeApi> {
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
      script.onerror = () => {
        apiPromise = null;
        reject(new Error('Unable to load YouTube IFrame Player API'));
      };
      document.head.appendChild(script);
    }
  });

  return apiPromise;
}

interface YouTubeSegmentPlayerProps {
  src: string;
  title: string;
  className: string;
}

export function YouTubeSegmentPlayer({ src, title, className }: YouTubeSegmentPlayerProps) {
  const iframeRef = useRef<HTMLIFrameElement | null>(null);
  const segment = getYouTubeSegment(src);

  useEffect(() => {
    let disposed = false;
    let player: YouTubeApiPlayer | null = null;
    let stopPlayback: (() => void) | null = null;

    if (!segment || !iframeRef.current) return undefined;

    void loadYouTubeIframeApi()
      .then((api) => {
        if (disposed || !iframeRef.current) return;
        player = new api.Player(iframeRef.current, {
          events: {
            onReady: (event) => {
              if (disposed) return;
              loadYouTubeSegment(event.target, segment);
              stopPlayback = monitorYouTubeSegmentPlayback(event.target, segment);
            }
          }
        });
      })
      .catch(() => {
        // 若 API 因网络策略不可用，仍保留带 start/end 参数的原生嵌入播放器。
      });

    return () => {
      disposed = true;
      stopPlayback?.();
      player?.destroy();
    };
  }, [src, segment?.startSeconds, segment?.endSeconds]);

  return (
    <iframe
      ref={iframeRef}
      title={title}
      src={src}
      class={className}
      allow="autoplay; encrypted-media; picture-in-picture; web-share"
      referrerPolicy="strict-origin-when-cross-origin"
      allowFullScreen
    />
  );
}
