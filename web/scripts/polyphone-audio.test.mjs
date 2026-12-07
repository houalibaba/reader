import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import ts from 'typescript';

const source = await readFile(new URL('../src/utils/pronunciation.ts', import.meta.url), 'utf8');
const { outputText } = ts.transpileModule(source, {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext }
});
const moduleUrl = `data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`;
const { characterSpeechRequest } = await import(moduleUrl);

function token(overrides = {}) {
  return {
    id: 'tok_0',
    token_index: 0,
    character: '行',
    pinyin: 'háng',
    word: '银行',
    word_index: 0,
    audio_url: '/media/audio/character-xing.mp3',
    is_polyphone: true,
    ...overrides
  };
}

test('uses the contextual word and skips character-only cached audio for a polyphone', () => {
  assert.deepEqual(characterSpeechRequest(token()), { audioUrl: '', text: '银行' });
});

test('keeps character audio for a non-polyphonic token', () => {
  assert.deepEqual(
    characterSpeechRequest(token({ character: '河', pinyin: 'hé', word: '小河', is_polyphone: false })),
    { audioUrl: '/media/audio/character-xing.mp3', text: '河' }
  );
});

test('does not pretend a character-only annotation supplies context', () => {
  assert.deepEqual(
    characterSpeechRequest(token({ word: '行' })),
    { audioUrl: '', text: '行' }
  );
});
