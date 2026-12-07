import type { SentenceToken } from '../api/client';

export interface CharacterSpeechRequest {
  audioUrl: string;
  text: string;
}

/**
 * Single-character cached audio cannot preserve a polyphone's contextual reading.
 * For annotated polyphones, speak the containing word instead of that cache entry.
 */
export function characterSpeechRequest(token: SentenceToken): CharacterSpeechRequest {
  const contextualWord = token.word?.trim() ?? '';
  const hasContextualWord =
    Boolean(token.is_polyphone) && contextualWord !== '' && contextualWord !== token.character;

  return {
    audioUrl: token.is_polyphone ? '' : token.audio_url,
    text: hasContextualWord ? contextualWord : token.character
  };
}
