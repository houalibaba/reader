import { useMemo } from 'preact/hooks';
import { SentenceToken } from '../api/client';

interface SentenceDisplayProps {
  tokens: SentenceToken[];
  activeWordIndex: number | null;
  activeTokenId: string | null;
  showPinyinHint: boolean;
  reviewChars?: Set<string>;
  newChars?: Set<string>;
  showLegend?: boolean;
  onTokenClick: (token: SentenceToken, spokenText?: string) => void;
}

const PUNCTUATION = new Set(['，', '。', '！', '？', '、', '：', '；', '“', '”', '‘', '’', '（', '）', ',', '.', '!', '?']);
const ENGLISH_JOINERS = new Set(["'", '’', '-']);
const ENGLISH_WORD_PATTERN = /^[\p{Script=Latin}\p{M}]+(?:['’\-][\p{Script=Latin}\p{M}]+)*$/u;

function isEnglishText(value: string): boolean {
  return ENGLISH_WORD_PATTERN.test(value);
}

interface WordGroup {
  key: string;
  wordIndex: number | null;
  isPunctGroup: boolean;
  isEnglish: boolean;
  tokens: SentenceToken[];
}

export function SentenceDisplay({
  tokens,
  activeWordIndex,
  activeTokenId,
  showPinyinHint,
  reviewChars,
  newChars,
  showLegend = true,
  onTokenClick
}: SentenceDisplayProps) {
  // 汉字仍按 word_index 分组；英文按词分组，空格作为词边界，不渲染成可点字符。
  const wordGroups = useMemo<WordGroup[]>(() => {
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
        // 将标点并入前一个词组，防止行首出现孤立标点。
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
      const firstEnglishToken = prev?.tokens.find((item) => isEnglishText(item.character));
      const previousWord = firstEnglishToken?.word.trim().toLocaleLowerCase() || '';
      const currentWord = tok.word.trim().toLocaleLowerCase();
      const sameEnglishWord = Boolean(
        isEnglish &&
        prev?.isEnglish &&
        previousWord &&
        isEnglishText(previousWord) &&
        previousWord === currentWord
      );
      const canJoin = Boolean(
        prev &&
        !prev.isPunctGroup &&
        !lastTokenIsPunctuation &&
        !separatedBySpace &&
        ((isEnglish && prev.isEnglish && (prev.wordIndex === tok.word_index || sameEnglishWord)) ||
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
  }, [tokens]);

  return (
    <div
      class="sentence-card-glass sentence-area"
      data-show-pinyin={showPinyinHint ? 'true' : 'false'}
      role="region"
      aria-label="故事句子阅读区"
    >
      <div class="sentence-tokens-wrap">
        {wordGroups.map((group) => {
          const isGroupHighlighted =
            activeWordIndex !== null &&
            group.wordIndex !== null &&
            group.wordIndex === activeWordIndex;

          if (group.isEnglish) {
            const englishTokens = group.tokens.filter(
              (tok) => isEnglishText(tok.character) || ENGLISH_JOINERS.has(tok.character)
            );
            const firstEnglishToken = englishTokens.find((tok) => isEnglishText(tok.character));
            const spokenText = englishTokens.map((tok) => tok.character).join('');
            const isWordSelected = Boolean(firstEnglishToken && activeTokenId === firstEnglishToken.id);
            return (
              <span
                key={group.key}
                class={`word-group word-group-english ${isGroupHighlighted ? 'word-group-active' : ''}`}
              >
                {firstEnglishToken && (
                  <button
                    type="button"
                    class={`english-word-button ${isWordSelected ? 'english-word-selected' : ''}`}
                    data-selected={isWordSelected ? 'true' : 'false'}
                    onPointerDown={(e) => {
                      if (e.pointerType === 'mouse' && e.button !== 0) return;
                      onTokenClick(firstEnglishToken, spokenText);
                    }}
                    onClick={(e) => {
                      if (e.detail === 0) onTokenClick(firstEnglishToken, spokenText);
                    }}
                    aria-label={`读单词 ${spokenText}`}
                  >
                    {spokenText}
                  </button>
                )}
                {group.tokens
                  .filter((tok) => PUNCTUATION.has(tok.character) && !ENGLISH_JOINERS.has(tok.character))
                  .map((tok) => (
                    <span key={tok.id} class="english-word-punctuation" aria-hidden="true">
                      {tok.character}
                    </span>
                  ))}
              </span>
            );
          }

          return (
            <span
              key={group.key}
              class={`word-group ${isGroupHighlighted ? 'word-group-active' : ''}`}
            >
              {group.tokens.map((tok) => {
                const isPunct = PUNCTUATION.has(tok.character);
                const isCharSelected = activeTokenId === tok.id;
                const hasValidPinyin = Boolean(tok.pinyin && tok.pinyin !== tok.character);
                // 默认隐藏拼音，仅在点击该字或家长显式开启全局拼音时显示。
                const shouldShowPinyin = !isPunct && hasValidPinyin && (showPinyinHint || isCharSelected);
                const isReviewChar = !isPunct && Boolean(reviewChars?.has(tok.character));
                const isNewChar = !isPunct && !isReviewChar && Boolean(newChars?.has(tok.character));
                const charRole = isReviewChar ? 'review' : isNewChar ? 'new' : 'normal';

                return (
                  <button
                    key={tok.id}
                    type="button"
                    disabled={isPunct}
                    data-punct={isPunct ? 'true' : 'false'}
                    data-selected={isCharSelected ? 'true' : 'false'}
                    data-char-role={charRole}
                    onPointerDown={(e) => {
                      if (isPunct) return;
                      if (e.pointerType === 'mouse' && e.button !== 0) return;
                      onTokenClick(tok);
                    }}
                    onClick={(e) => {
                      // 仅响应键盘无障碍触发，避免与 onPointerDown 重复触发。
                      if (e.detail === 0 && !isPunct) onTokenClick(tok);
                    }}
                    class={[
                      'char-hitbox',
                      'char-token',
                      isPunct ? 'char-punct' : 'char-interactive',
                      isReviewChar ? 'char-role-review' : '',
                      isNewChar ? 'char-role-new' : '',
                      isCharSelected ? 'char-selected is-speaking' : ''
                    ]
                      .filter(Boolean)
                      .join(' ')}
                    aria-label={
                      isPunct
                        ? tok.character
                        : `${isReviewChar ? '复习字 ' : isNewChar ? '新字 ' : ''}汉字 ${tok.character}，所属词 ${tok.word}`
                    }
                  >
                    <span
                      class={`char-pinyin ${shouldShowPinyin ? 'is-visible' : 'is-hidden'}`}
                      aria-hidden={!shouldShowPinyin}
                    >
                      {shouldShowPinyin ? tok.pinyin : '\u00A0'}
                    </span>
                    <span class="char-glyph char-hanzi">{tok.character}</span>
                  </button>
                );
              })}
            </span>
          );
        })}
      </div>

      {showLegend && (
        <div class="sentence-legend-bar" aria-label="字色说明">
          <span class="legend-pill legend-pill-review">复习字</span>
          {newChars && newChars.size > 0 && (
            <span class="legend-pill legend-pill-new">本篇新字</span>
          )}
          <span class="legend-pill legend-pill-hint">其余字点一下才出拼音</span>
        </div>
      )}
    </div>
  );
}
