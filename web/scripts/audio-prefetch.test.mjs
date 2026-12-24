import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import ts from 'typescript';

const source = await readFile(new URL('../src/audio/player.ts', import.meta.url), 'utf8');
const { outputText } = ts.transpileModule(source, {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext }
});
const moduleUrl = `data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`;
const { audioPlayer } = await import(moduleUrl);

const tick = () => new Promise((resolve) => setTimeout(resolve, 0));

test('prioritizes current polyphone audio and keeps prefetch slots until response bodies finish', async (t) => {
  const originalFetch = globalThis.fetch;
  const originalWindow = globalThis.window;
  t.after(() => {
    globalThis.fetch = originalFetch;
    if (originalWindow === undefined) delete globalThis.window;
    else globalThis.window = originalWindow;
  });

  globalThis.window = globalThis;
  const started = [];
  const finished = new Set();
  const resolveBodies = new Map();
  globalThis.fetch = async (input) => {
    const url = new URL(String(input), 'http://reader.local');
    const text = url.searchParams.get('text') || '';
    started.push(text);
    return {
      ok: true,
      arrayBuffer: () => new Promise((resolve) => {
        resolveBodies.set(text, () => {
          finished.add(text);
          resolve(new ArrayBuffer(1));
        });
      })
    };
  };

  audioPlayer.prefetchTexts(['older-audio-a', 'older-audio-b']);
  await tick();
  assert.deepEqual(started, ['older-audio-a', 'older-audio-b']);

  audioPlayer.prefetchTexts(['stale-audio-a', 'stale-audio-b']);
  audioPlayer.prefetchTexts(['银行'], 'zh-CN', true);
  await tick();
  assert.equal(started.length, 2, 'active workers should remain occupied while response bodies are downloading');

  resolveBodies.get('older-audio-a')();
  await tick();
  assert.equal(started[2], '银行', 'urgent contextual pronunciation should move ahead of queued prefetches');
  assert.equal(finished.has('older-audio-a'), true);

  resolveBodies.get('older-audio-b')();
  await tick();
  assert.equal(started[3], 'stale-audio-a');

  for (let attempt = 0; attempt < 8 && started.length < 5; attempt++) {
    for (const text of started) resolveBodies.get(text)?.();
    await tick();
  }
  for (const text of started) resolveBodies.get(text)?.();
  await tick();
  assert.equal(started.length, 5, 'all queued audio tasks should eventually start');
});
