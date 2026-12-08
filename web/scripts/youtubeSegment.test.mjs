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

test('keeps YouTube endSeconds active by monitoring without seekTo or playVideo calls', () => {
  const calls = [];
  let currentTime = 946.9;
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
    },
    getCurrentTime() {
      return currentTime;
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
  assert.deepEqual(calls, [
    ['clearInterval', 'segment-watch'],
    ['pauseVideo']
  ]);
  assert.equal(endedCount, 1);

  intervalCallback();
  cleanup();
  assert.equal(endedCount, 1);
  assert.equal(calls.filter(([name]) => name === 'clearInterval').length, 1);
});

test('ignores NaN and infinite time samples rather than falsely ending the clip', () => {
  const calls = [];
  let currentTime = Number.NaN;
  let intervalCallback;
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
    },
    getCurrentTime() {
      return currentTime;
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
  assert.deepEqual(calls, [['clearInterval', 'segment-watch'], ['pauseVideo']]);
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
    getCurrentTime: () => 300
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
