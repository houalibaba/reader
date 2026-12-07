import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import ts from 'typescript';

const source = await readFile(new URL('../src/utils/youtubeSegment.ts', import.meta.url), 'utf8');
const { outputText } = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2020 }
});
const youtubeSegment = await import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);

const boomTownEmbed = 'https://www.youtube-nocookie.com/embed/osUZ6MMekGM?start=236&end=947&enablejsapi=1';

test('reads the full Boom Town clip boundaries from the configured YouTube embed URL', () => {
  assert.deepEqual(youtubeSegment.getYouTubeSegment(boomTownEmbed), {
    startSeconds: 236,
    endSeconds: 947
  });
});

test('defaults the start to zero and rejects invalid URLs or non-increasing end times', () => {
  assert.deepEqual(youtubeSegment.getYouTubeSegment('https://www.youtube-nocookie.com/embed/osUZ6MMekGM'), {
    startSeconds: 0,
    endSeconds: null
  });
  assert.deepEqual(
    youtubeSegment.getYouTubeSegment('https://www.youtube-nocookie.com/embed/osUZ6MMekGM?start=236&end=200'),
    { startSeconds: 236, endSeconds: null }
  );
  assert.equal(youtubeSegment.getYouTubeSegment('https://example.com/embed/osUZ6MMekGM?start=236&end=947'), null);
});

test('seeks to the configured start, then pauses and pins playback at the end', () => {
  const calls = [];
  let currentTime = 0;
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
    seekTo(seconds, allowSeekAhead) {
      calls.push(['seekTo', seconds, allowSeekAhead]);
      currentTime = seconds;
    },
    playVideo() {
      calls.push(['playVideo']);
    },
    pauseVideo() {
      calls.push(['pauseVideo']);
    },
    getCurrentTime() {
      return currentTime;
    }
  };

  const cleanup = youtubeSegment.startYouTubeSegmentPlayback(
    player,
    { startSeconds: 236, endSeconds: 947 },
    () => { endedCount += 1; },
    scheduler
  );

  assert.deepEqual(calls, [['seekTo', 236, true], ['playVideo']]);
  assert.equal(intervalDelay, 100);

  currentTime = 946.9;
  intervalCallback();
  assert.deepEqual(calls, [['seekTo', 236, true], ['playVideo']]);

  currentTime = 947;
  intervalCallback();
  assert.deepEqual(calls.slice(2), [
    ['clearInterval', 'segment-watch'],
    ['pauseVideo'],
    ['seekTo', 947, true]
  ]);
  assert.equal(endedCount, 1);

  intervalCallback();
  cleanup();
  assert.equal(endedCount, 1);
  assert.equal(calls.filter(([name]) => name === 'clearInterval').length, 1);
});

test('cleanup stops the boundary watcher before the segment reaches its end', () => {
  const calls = [];
  const scheduler = {
    setInterval: () => 'segment-watch',
    clearInterval: (handle) => calls.push(handle)
  };
  const player = {
    seekTo() {},
    playVideo() {},
    pauseVideo() {},
    getCurrentTime: () => 300
  };

  const cleanup = youtubeSegment.startYouTubeSegmentPlayback(
    player,
    { startSeconds: 236, endSeconds: 947 },
    undefined,
    scheduler
  );
  cleanup();
  assert.deepEqual(calls, ['segment-watch']);
});
