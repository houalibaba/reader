import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import ts from 'typescript';

const source = await readFile(new URL('../src/utils/sentenceWords.ts', import.meta.url), 'utf8');
const { outputText } = ts.transpileModule(source, {
  compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.ESNext }
});
const moduleUrl = `data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`;
const { englishWordsFromTokens, groupSentenceTokens, spokenEnglishWord } = await import(moduleUrl);

function tokenizeAsReaderDoes(text) {
  return Array.from(text, (character, token_index) => ({
    id: `tok_${token_index}`,
    token_index,
    character,
    pinyin: character,
    word: character,
    word_index: token_index,
    audio_url: ''
  }));
}

test('joins adjacent English letters even when every letter has a different word_index', () => {
  const tokens = tokenizeAsReaderDoes('Apple pie');
  assert.deepEqual(englishWordsFromTokens(tokens), ['Apple', 'pie']);
  const groups = groupSentenceTokens(tokens).filter((group) => group.isEnglish);
  assert.deepEqual(groups.map(spokenEnglishWord), ['Apple', 'pie']);
});

test('keeps contractions and hyphenated words together', () => {
  assert.deepEqual(englishWordsFromTokens(tokenizeAsReaderDoes("can't re-enter")), ["can't", 're-enter']);
});

test('keeps punctuation out of speech and starts a new word after punctuation', () => {
  assert.deepEqual(englishWordsFromTokens(tokenizeAsReaderDoes('hello, world!')), ['hello', 'world']);
});
