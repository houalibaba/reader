import type { SentenceToken } from '../api/client';

const PUNCTUATION = new Set([
  '，', '。', '！', '？', '、', '：', '；', '“', '”', '‘', '’', '（', '）', ',', '.', '!', '?'
]);
const ENGLISH_JOINERS = new Set(["'", '’', '-']);
const ENGLISH_WORD_PATTERN = /^[\p{Script=Latin}\p{M}]+(?:['’\-][\p{Script=Latin}\p{M}]+)*$/u;

export interface WordGroup {
  key: string;
  wordIndex: number | null;
  isPunctGroup: boolean;
  isEnglish: boolean;
  tokens: SentenceToken[];
}

function isEnglishText(value: string): boolean {
  return ENGLISH_WORD_PATTERN.test(value);
}

/**
 * Group displayed tokens into tappable Chinese words and English words.
 * English tokenizers may emit each Latin letter with its own word_index and
 * word value, so contiguous Latin letters are joined by position, not by those
 * Chinese word-annotation fields. Whitespace and punctuation still separate words.
 */
export function groupSentenceTokens(tokens: SentenceToken[]): WordGroup[] {
  const groups: WordGroup[] = [];
  let hasSpaceSinceLastToken = false;

  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    if (/^\s+$/.test(tok.character)) {
      hasSpaceSinceLastToken = true;
      continue;
    }

    const separatedBySpace = hasSpaceSinceLastToken;
    hasSpaceSinceLastToken = false;
    const prev = groups[groups.length - 1];

    if (ENGLISH_JOINERS.has(tok.character) && prev?.isEnglish && !separatedBySpace) {
      prev.tokens.push(tok);
      continue;
    }

    const isPunct = PUNCTUATION.has(tok.character);
    if (isPunct) {
      // Keep punctuation attached to the preceding word so it does not wrap alone.
      if (groups.length > 0) {
        groups[groups.length - 1].tokens.push(tok);
      } else {
        groups.push({
          key: `punct_${tok.id}_${i}`,
          wordIndex: null,
          isPunctGroup: true,
          isEnglish: false,
          tokens: [tok]
        });
      }
      continue;
    }

    const isEnglish = isEnglishText(tok.character);
    const previousToken = prev?.tokens[prev.tokens.length - 1];
    const lastTokenIsPunctuation = Boolean(previousToken && PUNCTUATION.has(previousToken.character));
    const canJoin = Boolean(
      prev &&
      !prev.isPunctGroup &&
      !lastTokenIsPunctuation &&
      !separatedBySpace &&
      ((isEnglish && prev.isEnglish) ||
        (!isEnglish && !prev.isEnglish && prev.wordIndex !== null && prev.wordIndex === tok.word_index))
    );

    if (canJoin && prev) {
      prev.tokens.push(tok);
    } else {
      groups.push({
        key: `word_${tok.word_index}_${tok.id}_${i}`,
        wordIndex: tok.word_index,
        isPunctGroup: false,
        isEnglish,
        tokens: [tok]
      });
    }
  }

  return groups;
}

/** Return the spoken English word represented by a group, without trailing punctuation. */
export function spokenEnglishWord(group: WordGroup): string {
  return group.tokens
    .filter((tok) => isEnglishText(tok.character) || ENGLISH_JOINERS.has(tok.character))
    .map((tok) => tok.character)
    .join('');
}

/** Extract unique English words for warming the router's TTS cache before a tap. */
export function englishWordsFromTokens(tokens: SentenceToken[]): string[] {
  return Array.from(
    new Set(
      groupSentenceTokens(tokens)
        .filter((group) => group.isEnglish)
        .map(spokenEnglishWord)
        .filter(Boolean)
    )
  );
}

export function isEnglishPunctuation(character: string): boolean {
  return PUNCTUATION.has(character) && !ENGLISH_JOINERS.has(character);
}

export function isPunctuationCharacter(character: string): boolean {
  return PUNCTUATION.has(character);
}
