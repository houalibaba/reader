import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import ts from 'typescript';

const source = await readFile(new URL('../src/utils/youtubeDiagnostics.ts', import.meta.url), 'utf8');
const componentSource = await readFile(new URL('../src/components/YouTubeSegmentPlayer.tsx', import.meta.url), 'utf8');
const { outputText } = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2020 }
});
const diagnostics = await import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);

test('diagnostic mode is off by default and only enabled by youtubeDiag=1', () => {
  assert.equal(diagnostics.isYouTubeDiagnosticsEnabled(''), false);
  assert.equal(diagnostics.isYouTubeDiagnosticsEnabled('?other=1'), false);
  assert.equal(diagnostics.isYouTubeDiagnosticsEnabled('?youtubeDiag=0'), false);
  assert.equal(diagnostics.isYouTubeDiagnosticsEnabled('?youtubeDiag=1'), true);
  assert.equal(diagnostics.isYouTubeDiagnosticsEnabled('?other=1&youtubeDiag=1'), true);
});

test('diagnostic report distinguishes script load from API ready and includes clip/time details', () => {
  const report = diagnostics.formatYouTubeDiagnostics({
    scriptStatus: 'loaded',
    apiStatus: 'ready',
    playerStatus: 'ready',
    playerState: 'playing',
    loadCallStatus: 'invoked',
    currentSeconds: 754.5,
    lastEvent: 'loadVideoById returned',
    error: null
  }, {
    videoId: 'osUZ6MMekGM',
    startSeconds: 236,
    endSeconds: 947
  });

  assert.match(report, /IFrame API script: loaded/);
  assert.match(report, /IFrame API ready: ready/);
  assert.match(report, /Player onReady: ready/);
  assert.match(report, /Player state: playing/);
  assert.match(report, /Requested clip: osUZ6MMekGM 3:56 \(236s\)–15:47 \(947s\)/);
  assert.match(report, /loadVideoById: invoked/);
  assert.match(report, /Current playback: 12:34\.5 \(754\.5 s\)/);
  assert.match(report, /Last event: loadVideoById returned/);
  assert.match(report, /Error: none/);
});

test('diagnostic report preserves the YouTube player error code and unavailable time', () => {
  const report = diagnostics.formatYouTubeDiagnostics({
    scriptStatus: 'loaded',
    apiStatus: 'ready',
    playerStatus: 'error',
    playerState: 'unknown',
    loadCallStatus: 'not attempted',
    currentSeconds: null,
    lastEvent: 'YouTube onError',
    error: 'YouTube player error code 150'
  }, null);

  assert.match(report, /Player onReady: error/);
  assert.match(report, /Requested clip: not parsed/);
  assert.match(report, /Current playback: unavailable/);
  assert.match(report, /Error: YouTube player error code 150/);
});

test('shared player wires diagnostics to the API lifecycle and keeps its panel opt-in', () => {
  assert.match(componentSource, /isYouTubeDiagnosticsEnabled\(window\.location\.search\)/);
  assert.match(componentSource, /onReady:\s*\(event\)/);
  assert.match(componentSource, /onError:\s*\(event\)/);
  assert.match(componentSource, /getCurrentTime\(\)/);
  assert.match(componentSource, /loadYouTubeIframeApi\(/);
  assert.match(componentSource, /scriptStatus:\s*'loaded'/);
  assert.match(componentSource, /diagnosticsEnabled\s*&&\s*\(/);
  assert.match(componentSource, /formatYouTubeDiagnostics\(/);
});
