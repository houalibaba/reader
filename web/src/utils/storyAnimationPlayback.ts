import { useRef } from 'preact/hooks';
import { apiClient, StoryAnimationView } from '../api/client';

interface ActivePlayback {
  childId: string;
  storyId: string;
  mediaType: StoryAnimationView['media_type'];
  startedAt: string;
  watchedMs: number;
  playingSince: number | null;
  completed: boolean;
}

export function useStoryAnimationViewRecorder(childId?: string) {
  const activeRef = useRef<ActivePlayback | null>(null);

  const start = (storyId: string, mediaType: StoryAnimationView['media_type']) => {
    activeRef.current = {
      childId: childId || '',
      storyId,
      mediaType,
      startedAt: new Date().toISOString(),
      watchedMs: 0,
      playingSince: mediaType === 'image' ? Date.now() : null,
      completed: false
    };
  };

  const setPlaying = (playing: boolean) => {
    const active = activeRef.current;
    if (!active) return;
    if (playing && active.playingSince === null) {
      active.playingSince = Date.now();
    } else if (!playing && active.playingSince !== null) {
      active.watchedMs += Math.max(0, Date.now() - active.playingSince);
      active.playingSince = null;
    }
  };

  const markCompleted = () => {
    setPlaying(false);
    if (activeRef.current) activeRef.current.completed = true;
  };

  const finish = () => {
    const active = activeRef.current;
    if (!active) return;
    setPlaying(false);
    activeRef.current = null;
    const watchedSeconds = Math.floor(active.watchedMs / 1000);
    if (!active.childId || watchedSeconds < 1) return;
    void apiClient.createStoryAnimationView(active.childId, {
      story_id: active.storyId,
      media_type: active.mediaType,
      started_at: active.startedAt,
      watched_seconds: watchedSeconds,
      completed: active.completed
    }).catch(() => undefined);
  };

  return { start, setPlaying, markCompleted, finish };
}
