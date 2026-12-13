import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import ts from 'typescript';

const source = await readFile(new URL('../src/utils/rewardAnimation.ts', import.meta.url), 'utf8');
const mainSource = await readFile(new URL('../src/main.tsx', import.meta.url), 'utf8');
const { outputText } = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2020 }
});
const rewardAnimation = await import(`data:text/javascript;base64,${Buffer.from(outputText).toString('base64')}`);

const videoId = 'KrL0Wu-p7C0';
const expectedSegment = `https://www.youtube-nocookie.com/embed/${videoId}?start=212&end=327&enablejsapi=1&autoplay=1&playsinline=1`;

test('converts YouTube embed links and preserves start/end segment parameters', () => {
  assert.equal(
    rewardAnimation.getYouTubeEmbedUrl(`https://www.youtube.com/embed/${videoId}?start=212&end=327`),
    expectedSegment
  );
});

test('supports YouTube Music links while preserving requested clip boundaries', () => {
  assert.equal(
    rewardAnimation.getYouTubeEmbedUrl(`https://music.youtube.com/watch?v=${videoId}&start=212&end=327`),
    expectedSegment
  );
});

test('preserves the Boom Town Gist segment from story animation URL through iframe URL', () => {
  const gistUrl = 'https://www.youtube.com/embed/osUZ6MMekGM?start=236&end=947';
  const animation = rewardAnimation.buildStoryRewardAnimation({
    story_id: 'boom-town-outlaw',
    animation_url: gistUrl
  });

  assert.equal(animation?.url, gistUrl);
  assert.ok(animation);
  assert.equal(
    rewardAnimation.getYouTubeEmbedUrl(animation.url),
    'https://www.youtube-nocookie.com/embed/osUZ6MMekGM?start=236&end=947&enablejsapi=1&autoplay=1&playsinline=1'
  );
});

test('routes Boom Town reward playback through the segment-capable YouTube player', () => {
  const playback = rewardAnimation.resolveStoryRewardPlayback(
    { url: 'https://www.youtube.com/embed/osUZ6MMekGM?start=236&end=947', media_type: 'video' },
    'https://reader.example'
  );

  assert.deepEqual(playback, {
    kind: 'youtube',
    src: 'https://www.youtube-nocookie.com/embed/osUZ6MMekGM?start=236&end=947&enablejsapi=1&autoplay=1&playsinline=1&origin=https%3A%2F%2Freader.example'
  });
});

test('keeps non-YouTube videos and image animations on their existing media paths', () => {
  assert.deepEqual(
    rewardAnimation.resolveStoryRewardPlayback({ url: 'https://cdn.example/story.mp4', media_type: 'video' }),
    { kind: 'video', src: 'https://cdn.example/story.mp4' }
  );
  assert.deepEqual(
    rewardAnimation.resolveStoryRewardPlayback({ url: 'https://cdn.example/story.gif', media_type: 'image' }),
    { kind: 'image', src: 'https://cdn.example/story.gif' }
  );
});

test('bookshelf animation playback routes YouTube stories through the segment player', () => {
  assert.match(mainSource, /openStoryAnimation\(storyAnim\)/);
  assert.match(mainSource, /resolveStoryRewardPlayback\(playingStoryAnim,\s*window\.location\.origin\)/);
  assert.match(mainSource, /<YouTubeSegmentPlayer[\s\S]*?src=\{playingStoryAnimPlayback\.src\}/);
  assert.match(mainSource, /onPlaybackStateChange=\{playbackRecorder\.setPlaying\}/);
});

test('previously completed stories keep their animation replay button available', () => {
  assert.match(mainSource, /unlockedStoryIds\.has\(st\.id\)\s*\|\|\s*st\.has_completed/);
});

test('Minecraft avatar palette includes Ender Dragon and Wither Storm and has no emoji fallback', () => {
  assert.match(mainSource, /minecraft-ender-dragon/);
  assert.match(mainSource, /minecraft-wither-storm/);
  assert.match(mainSource, /return PROFILE_AVATARS\.some\([\s\S]*?\? normalized : 'minecraft-jesse'/);
  assert.doesNotMatch(mainSource, /输入表情 \/ 自定义头像标识/);
});

test('animation playback recorder submits actual watched seconds and completion status', async () => {
  const playbackSource = await readFile(new URL('../src/utils/storyAnimationPlayback.ts', import.meta.url), 'utf8');
  assert.match(playbackSource, /watched_seconds: watchedSeconds/);
  assert.match(playbackSource, /completed: active\.completed/);
});

test('adds the current site origin so the IFrame API can control the player safely', () => {
  assert.equal(
    rewardAnimation.getYouTubeEmbedUrl(
      `https://www.youtube.com/embed/${videoId}?start=212&end=327`,
      'https://reader.example'
    ),
    `${expectedSegment}&origin=https%3A%2F%2Freader.example`
  );
});

test('converts YouTube watch links to embeds with their requested segment', () => {
  assert.equal(
    rewardAnimation.getYouTubeEmbedUrl(`https://www.youtube.com/watch?v=${videoId}&start=212&end=327`),
    expectedSegment
  );
});

test('supports short links and YouTube time notation', () => {
  assert.equal(
    rewardAnimation.getYouTubeEmbedUrl(`https://youtu.be/${videoId}?t=3m32s&end=327`),
    expectedSegment
  );
});

test('rejects unrelated hosts and malformed video IDs', () => {
  assert.equal(rewardAnimation.getYouTubeEmbedUrl(`https://youtube.com.evil.example/embed/${videoId}`), null);
  assert.equal(rewardAnimation.getYouTubeEmbedUrl('https://www.youtube.com/embed/bad-id'), null);
});

test('keeps direct video and image story animations classified as before', () => {
  const video = rewardAnimation.buildStoryRewardAnimation({ id: 'story-1', animation_url: 'https://cdn.example/story.mp4' });
  const image = rewardAnimation.buildStoryRewardAnimation({ id: 'story-2', reward_animation: { url: 'https://cdn.example/story.gif' } });
  const youtube = rewardAnimation.buildStoryRewardAnimation({ id: 'story-3', animation_url: `https://youtu.be/${videoId}?start=10&end=20` });
  assert.equal(video?.media_type, 'video');
  assert.equal(video?.url, 'https://cdn.example/story.mp4');
  assert.equal(image?.media_type, 'image');
  assert.equal(youtube?.media_type, 'video');
});
