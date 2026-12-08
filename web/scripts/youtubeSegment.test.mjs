import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import ts from 'typescript';

const source = await readFile(new URL('../src/utils/youtubeSegment.ts', import.meta.url), 'utf8');
const readerPageSource = await readFile(new URL('../src/pages/ReaderPage.tsx', import.meta.url), 'utf8');
const playerComponentSource = await readFile(new URL('../src/components/YouTubeSegmentPlayer.tsx', import.meta.url), 'utf8');
const { outputText } = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2020 }
});
const youtubeSegment = await import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);

const boomTownEmbed = 'https://www.youtube-nocookie.com/embed/osUZ6MMekGM?start=236&end=947&enablejsapi=1';

test('reads the full Boom Town clip boundaries from the configured YouTube embed URL', () => {
  assert.deepEqual(youtubeSegment.getYouTubeSegment(boomTownEmbed), {
    videoId: 'osUZ6MMekGM',
    startSeconds: 236,
    endSeconds: 947
  });
});

test('loads the exact clip using object-syntax loadVideoById startSeconds and endSeconds', () => {
  const calls = [];
  const segment = youtubeSegment.getYouTubeSegment(boomTownEmbed);
  assert.ok(segment);

  youtubeSegment.loadYouTubeSegment({
    loadVideoById(options) {
      calls.push(options);
    },
    seekTo() {
      calls.push('seekTo');
    }
  }, segment);

  assert.deepEqual(calls, [{
    videoId: 'osUZ6MMekGM',
    startSeconds: 236,
    endSeconds: 947
  }]);
});

test('does not reload ordinary YouTube videos when no clip boundary is configured', () => {
  const calls = [];
  const segment = youtubeSegment.getYouTubeSegment('https://www.youtube-nocookie.com/embed/osUZ6MMekGM');
  assert.ok(segment);
  youtubeSegment.loadYouTubeSegment({ loadVideoById: (options) => calls.push(options) }, segment);
  assert.deepEqual(calls, []);
});

test('initializes the explicit clip load from the shared player ready event', () => {
  assert.match(playerComponentSource, /loadYouTubeSegment\(event\.target,\s*segment\)/);
});

test('Reader completion playback sends the configured YouTube URL to the segment player', () => {
  assert.match(readerPageSource, /getYouTubeEmbedUrl\(playingRewardAnim\.url,\s*window\.location\.origin\)/);
  assert.match(readerPageSource, /<YouTubeSegmentPlayer[\s\S]*?src=\{rewardYoutubeEmbedUrl\}/);
});

test('defaults the start to zero and rejects invalid URLs or non-increasing end times', () => {
  assert.deepEqual(youtubeSegment.getYouTubeSegment('https://www.youtube-nocookie.com/embed/osUZ6MMekGM'), {
    videoId: 'osUZ6MMekGM',
    startSeconds: 0,
    endSeconds: null
  });
  assert.deepEqual(
    youtubeSegment.getYouTubeSegment('https://www.youtube-nocookie.com/embed/osUZ6MMekGM?start=236&end=200'),
    { videoId: 'osUZ6MMekGM', startSeconds: 236, endSeconds: null }
  );
  assert.equal(youtubeSegment.getYouTubeSegment('https://example.com/embed/osUZ6MMekGM?start=236&end=947'), null);
});

test('keeps the boundary guard active after natural end and clamps manual seeks beyond it', () => {
  const calls = [];
  let currentTime = 946.9;
  let playerState = 1;
  let intervalCallback;
  let intervalDelay;
  let endedCount = 0;
  const scheduler = {
    setInterval(callback, delayMs) {
      intervalCallback = callback;
      intervalDelay = delayMs;
      return 'segment-watch';
    },
    clearInterval(handle) {
      calls.push(['clearInterval', handle]);
    }
  };
  const player = {
    pauseVideo() {
      calls.push(['pauseVideo']);
      playerState = 2;
    },
    getCurrentTime() {
      return currentTime;
    },
    getPlayerState() {
      return playerState;
    },
    seekTo(seconds, allowSeekAhead) {
      calls.push(['seekTo', seconds, allowSeekAhead]);
      currentTime = seconds;
      playerState = 2;
    }
  };

  const cleanup = youtubeSegment.monitorYouTubeSegmentPlayback(
    player,
    { videoId: 'osUZ6MMekGM', startSeconds: 236, endSeconds: 947 },
    () => { endedCount += 1; },
    scheduler
  );

  assert.deepEqual(calls, []);
  assert.equal(intervalDelay, 100);
  intervalCallback();
  assert.deepEqual(calls, []);

  currentTime = 947;
  intervalCallback();
  assert.deepEqual(calls, [['pauseVideo']]);
  assert.equal(endedCount, 1);
  assert.equal(calls.filter(([name]) => name === 'clearInterval').length, 0);

  // A user can still drag the native timeline. The guard pauses and seeks back
  // into the requested range, without destroying its interval at the first end.
  currentTime = 1200;
  playerState = 1;
  intervalCallback();
  assert.deepEqual(calls, [
    ['pauseVideo'],
    ['pauseVideo'],
    ['seekTo', 947, true]
  ]);
  assert.equal(calls.filter(([name]) => name === 'clearInterval').length, 0);
  assert.equal(endedCount, 1);

  currentTime = 947;
  playerState = 2;
  intervalCallback();
  playerState = 1;
  intervalCallback();
  assert.deepEqual(calls.at(-1), ['pauseVideo']);
  assert.equal(calls.filter(([name]) => name === 'clearInterval').length, 0);

  cleanup();
  assert.equal(calls.filter(([name]) => name === 'clearInterval').length, 1);
  const callCountAfterCleanup = calls.length;
  intervalCallback();
  assert.equal(calls.length, callCountAfterCleanup);
});

test('ignores NaN and infinite time samples rather than falsely ending the clip', () => {
  const calls = [];
  let currentTime = Number.NaN;
  let intervalCallback;
  let playerState = 1;
  const scheduler = {
    setInterval(callback) {
      intervalCallback = callback;
      return 'segment-watch';
    },
    clearInterval(handle) {
      calls.push(['clearInterval', handle]);
    }
  };
  const player = {
    pauseVideo() {
      calls.push(['pauseVideo']);
      playerState = 2;
    },
    getCurrentTime() {
      return currentTime;
    },
    getPlayerState() {
      return playerState;
    },
    seekTo() {
      calls.push(['seekTo']);
    }
  };
  const cleanup = youtubeSegment.monitorYouTubeSegmentPlayback(
    player,
    { videoId: 'osUZ6MMekGM', startSeconds: 236, endSeconds: 947 },
    undefined,
    scheduler
  );

  intervalCallback();
  currentTime = Number.POSITIVE_INFINITY;
  intervalCallback();
  assert.deepEqual(calls, []);

  currentTime = 947;
  intervalCallback();
  assert.deepEqual(calls, [['pauseVideo']]);
  cleanup();
  assert.deepEqual(calls, [['pauseVideo'], ['clearInterval', 'segment-watch']]);
});

test('does not seek from time zero while the requested segment is still buffering', () => {
  const calls = [];
  let currentTime = 0;
  let playerState = 3;
  let intervalCallback;
  const scheduler = {
    setInterval(callback) {
      intervalCallback = callback;
      return 'segment-watch';
    },
    clearInterval() {}
  };
  const player = {
    pauseVideo() {},
    getCurrentTime() {
      return currentTime;
    },
    getPlayerState() {
      return playerState;
    },
    seekTo(seconds) {
      calls.push(seconds);
    }
  };
  const cleanup = youtubeSegment.monitorYouTubeSegmentPlayback(
    player,
    { videoId: 'osUZ6MMekGM', startSeconds: 236, endSeconds: 947 },
    undefined,
    scheduler
  );

  intervalCallback();
  assert.deepEqual(calls, []);
  currentTime = 236;
  playerState = 1;
  intervalCallback();
  assert.deepEqual(calls, []);
  cleanup();
});

test('clamps a manual seek before the configured start after playback begins', () => {
  const calls = [];
  let currentTime = 235;
  let intervalCallback;
  const scheduler = {
    setInterval(callback) {
      intervalCallback = callback;
      return 'segment-watch';
    },
    clearInterval() {}
  };
  const player = {
    pauseVideo() {},
    getCurrentTime() {
      return currentTime;
    },
    getPlayerState() {
      return 1;
    },
    seekTo(seconds, allowSeekAhead) {
      calls.push(['seekTo', seconds, allowSeekAhead]);
      currentTime = seconds;
    }
  };

  const cleanup = youtubeSegment.monitorYouTubeSegmentPlayback(
    player,
    { videoId: 'osUZ6MMekGM', startSeconds: 236, endSeconds: 947 },
    undefined,
    scheduler
  );

  intervalCallback();
  assert.deepEqual(calls, [['seekTo', 236, true]]);
  intervalCallback();
  assert.deepEqual(calls, [['seekTo', 236, true]]);
  cleanup();
});

test('cleanup stops the boundary watcher before the segment reaches its end', () => {
  const calls = [];
  const scheduler = {
    setInterval: () => 'segment-watch',
    clearInterval: (handle) => calls.push(handle)
  };
  const player = {
    pauseVideo() {},
    getCurrentTime: () => 300,
    getPlayerState: () => 1,
    seekTo() {}
  };

  const cleanup = youtubeSegment.monitorYouTubeSegmentPlayback(
    player,
    { videoId: 'osUZ6MMekGM', startSeconds: 236, endSeconds: 947 },
    undefined,
    scheduler
  );
  cleanup();
  assert.deepEqual(calls, ['segment-watch']);
});
