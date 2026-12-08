import { render } from 'preact';
import { useEffect, useMemo, useRef, useState } from 'preact/hooks';
import {
  apiClient,
  ChildProfile,
  ReadingSession,
  StorySummary,
  StoryVersionDetail
} from './api/client';
import { GuardianPage } from './pages/GuardianPage';
import { ReaderPage } from './pages/ReaderPage';
import { YouTubeSegmentPlayer } from './components/YouTubeSegmentPlayer';
import { eventQueue } from './queue/offlineQueue';
import {
  buildStoryRewardAnimation,
  resolveStoryRewardPlayback,
  getUnlockedStoryIdSet,
  sortStoriesNewestFirst,
  StoryRewardAnimation
} from './utils/rewardAnimation';
import './styles.css';
import './reader-theme.css';
import './admin-theme.css';

const PROFILE_AVATARS = [
  { value: 'minecraft-jesse', label: 'Jesse', skin: '#e8b893', hair: '#513a2e', shirt: '#ad5142' },
  { value: 'minecraft-petra', label: 'Petra', skin: '#d7a477', hair: '#bd693b', shirt: '#5d5941' },
  { value: 'minecraft-axel', label: 'Axel', skin: '#d9a27b', hair: '#94482f', shirt: '#7e493d' },
  { value: 'minecraft-olivia', label: 'Olivia', skin: '#9a5d46', hair: '#211b20', shirt: '#66517d' },
  { value: 'minecraft-lukas', label: 'Lukas', skin: '#efc49a', hair: '#d8bd79', shirt: '#4c82a4' },
  { value: 'minecraft-ivor', label: 'Ivor', skin: '#e4c9a7', hair: '#ab8a43', shirt: '#586a46' },
  { value: 'minecraft-gabriel', label: 'Gabriel', skin: '#87513e', hair: '#211d20', shirt: '#596c79' },
  { value: 'minecraft-soren', label: 'Soren', skin: '#d8bda1', hair: '#64615a', shirt: '#70635c' },
  { value: 'minecraft-ellegaard', label: 'Ellegaard', skin: '#d8a881', hair: '#50372f', shirt: '#6c5f82' },
  { value: 'minecraft-magnus', label: 'Magnus', skin: '#e3b28e', hair: '#ab4d32', shirt: '#4b3a3c' },
  { value: 'minecraft-aiden', label: 'Aiden', skin: '#d9a37c', hair: '#50372e', shirt: '#776653' },
  { value: 'minecraft-steve', label: 'Steve', skin: '#c9916c', hair: '#392c29', shirt: '#39a5a2' },
  { value: 'minecraft-alex', label: 'Alex', skin: '#efbd91', hair: '#c87332', shirt: '#5d8c45' },
  { value: 'minecraft-reuben', label: 'Reuben', kind: 'pig', skin: '#eea5a0' },
  { value: 'minecraft-creeper', label: '苦力怕', kind: 'creeper' },
  { value: 'minecraft-enderman', label: '末影人', kind: 'enderman' },
  { value: 'minecraft-zombie', label: '僵尸', kind: 'zombie', skin: '#6fa66b', hair: '#405f51', shirt: '#426eab' }
];

const LEGACY_AVATAR_MAP: Record<string, string> = {
  '🐻': 'minecraft-jesse',
  '🐼': 'minecraft-petra',
  '🐱': 'minecraft-olivia',
  '🐰': 'minecraft-lukas',
  '🦊': 'minecraft-axel',
  '⭐': 'minecraft-gabriel'
};

function normalizeAvatar(avatar: string): string {
  return LEGACY_AVATAR_MAP[avatar] || avatar;
}

function AvatarMark({ avatar, large = false }: { avatar: string; large?: boolean }) {
  const character = PROFILE_AVATARS.find((choice) => choice.value === normalizeAvatar(avatar));
  const sizeClass = `profile-avatar-character ${large ? 'large' : ''}`;
  if (!character) {
    return <span class={`profile-avatar-emoji ${large ? 'large' : ''}`} aria-hidden="true">{avatar || 'minecraft-jesse'}</span>;
  }
  if (character.kind === 'creeper') {
    return (
      <svg class={sizeClass} viewBox="0 0 32 32" role="img" aria-label={character.label}>
        <title>{character.label}</title>
        <rect x="5" y="3" width="22" height="25" fill="#62a94d" />
        <rect x="8" y="6" width="5" height="5" fill="#76bb5e" />
        <rect x="20" y="4" width="5" height="4" fill="#498a3c" />
        <rect x="7" y="17" width="4" height="4" fill="#4f8c40" />
        <rect x="22" y="13" width="4" height="6" fill="#78ba5e" />
        <rect x="11" y="11" width="3" height="6" fill="#15251a" />
        <rect x="18" y="11" width="3" height="6" fill="#15251a" />
        <rect x="14" y="17" width="4" height="6" fill="#15251a" />
        <rect x="11" y="22" width="10" height="4" fill="#15251a" />
      </svg>
    );
  }
  if (character.kind === 'enderman') {
    return (
      <svg class={sizeClass} viewBox="0 0 32 32" role="img" aria-label={character.label}>
        <title>{character.label}</title>
        <rect x="8" y="2" width="16" height="28" fill="#211c2c" />
        <rect x="10" y="4" width="12" height="20" fill="#30283e" />
        <rect x="10" y="12" width="5" height="2" fill="#d985ff" />
        <rect x="17" y="12" width="5" height="2" fill="#d985ff" />
        <rect x="11" y="13" width="3" height="1" fill="#f0b0ff" />
        <rect x="18" y="13" width="3" height="1" fill="#f0b0ff" />
      </svg>
    );
  }
  if (character.kind === 'pig') {
    return (
      <svg class={sizeClass} viewBox="0 0 32 32" role="img" aria-label={character.label}>
        <title>{character.label}（Minecraft：故事模式）</title>
        <rect x="7" y="4" width="18" height="21" fill={character.skin} />
        <rect x="5" y="6" width="5" height="6" fill="#d98482" />
        <rect x="22" y="6" width="5" height="6" fill="#d98482" />
        <rect x="11" y="10" width="3" height="3" fill="#302528" />
        <rect x="19" y="10" width="3" height="3" fill="#302528" />
        <rect x="12" y="15" width="8" height="5" fill="#d88180" />
        <rect x="14" y="16" width="2" height="2" fill="#754a4a" />
        <rect x="18" y="16" width="2" height="2" fill="#754a4a" />
        <rect x="6" y="23" width="20" height="5" fill="#a13f37" />
      </svg>
    );
  }
  const skin = character.kind === 'zombie' ? '#6fa66b' : character.skin || '#e8b893';
  const hair = character.kind === 'zombie' ? '#405f51' : character.hair || '#513a2e';
  const shirt = character.kind === 'zombie' ? '#426eab' : character.shirt || '#ad5142';
  return (
    <svg class={sizeClass} viewBox="0 0 32 32" role="img" aria-label={`${character.label}（Minecraft）`}>
      <title>{character.label}（Minecraft）</title>
      <rect x="7" y="3" width="18" height="5" fill={hair} />
      <rect x="5" y="7" width="4" height="11" fill={hair} />
      <rect x="23" y="7" width="4" height="8" fill={hair} />
      <rect x="8" y="8" width="16" height="14" fill={skin} />
      <rect x="8" y="7" width="16" height="3" fill={hair} />
      <rect x="11" y="13" width="3" height="2" fill="#273039" />
      <rect x="19" y="13" width="3" height="2" fill="#273039" />
      <rect x="14" y="17" width="4" height="2" fill="#a65d50" />
      <rect x="12" y="22" width="8" height="3" fill={skin} />
      <rect x="5" y="25" width="22" height="7" fill={shirt} />
      <rect x="14" y="25" width="4" height="7" fill="#344b51" />
      {character.value === 'minecraft-ivor' && <rect x="13" y="18" width="6" height="2" fill="#f0e6d2" />}
    </svg>
  );
}

export function App() {
  const [children, setChildren] = useState<ChildProfile[]>([]);
  const [activeChild, setActiveChild] = useState<ChildProfile | null>(null);
  const [readingMode, setReadingMode] = useState<'solo' | 'accompanied'>('solo');
  const [showPinyinHint, setShowPinyinHint] = useState<boolean>(false);
  const [stories, setStories] = useState<StorySummary[]>([]);
  const [activeSession, setActiveSession] = useState<ReadingSession | null>(null);
  const [activeStoryDetail, setActiveStoryDetail] = useState<StoryVersionDetail | null>(null);
  const [showGuardian, setShowGuardian] = useState<boolean>(false);
  const [pendingQueueCount, setPendingQueueCount] = useState<number>(0);
  const [newChildName, setNewChildName] = useState<string>('');
  const [errorMsg, setErrorMsg] = useState<string>('');
  const [openingStoryId, setOpeningStoryId] = useState<string | null>(null);
  const [failedCoverIds, setFailedCoverIds] = useState<Record<string, boolean>>({});

  // 1 对 1 专属动画播放弹窗（仅在故事卡片上对该篇已解锁动画展示入口）
  const [playingStoryAnim, setPlayingStoryAnim] = useState<StoryRewardAnimation | null>(null);
  const playingStoryAnimPlayback = playingStoryAnim
    ? resolveStoryRewardPlayback(playingStoryAnim, window.location.origin)
    : null;
  const animDialogRef = useRef<HTMLDialogElement | null>(null);
  const [showProfileEditor, setShowProfileEditor] = useState<boolean>(false);
  const [profileName, setProfileName] = useState<string>('');
  const [profileAvatar, setProfileAvatar] = useState<string>('minecraft-jesse');
  const [profileError, setProfileError] = useState<string>('');
  const [savingProfile, setSavingProfile] = useState<boolean>(false);
  const profileDialogRef = useRef<HTMLDialogElement | null>(null);

  const sortedStories = useMemo(() => sortStoriesNewestFirst(stories), [stories]);
  const unlockedStoryIds = useMemo(
    () => getUnlockedStoryIdSet(activeChild?.id),
    [activeChild?.id, stories, activeSession]
  );

  useEffect(() => {
    document.body.dataset.mode = showGuardian ? 'admin' : 'reader';
  }, [showGuardian]);

  useEffect(() => {
    const dialog = animDialogRef.current;
    if (!dialog) return;
    if (playingStoryAnim) {
      if (!dialog.open && typeof dialog.showModal === 'function') {
        dialog.showModal();
      }
    } else if (dialog.open) {
      dialog.close();
    }
  }, [playingStoryAnim]);

  useEffect(() => {
    const dialog = profileDialogRef.current;
    if (!dialog) return;
    if (showProfileEditor) {
      if (!dialog.open && typeof dialog.showModal === 'function') dialog.showModal();
    } else if (dialog.open) {
      dialog.close();
    }
  }, [showProfileEditor]);

  const loadInitialData = async (selectedChildId?: string) => {
    try {
      setErrorMsg('');
      let kids = await apiClient.listChildren();
      if (kids.length === 0) {
        const defaultChild = await apiClient.createChild({
          name: '六六',
          avatar: 'minecraft-jesse',
          learning_stage: '学龄前/一年级'
        });
        kids = [defaultChild];
      }
      setChildren(kids);
      const current = kids.find((k) => k.id === selectedChildId) || kids[0] || null;
      setActiveChild(current);

      const storyList = await apiClient.listStories(current?.id);
      setStories(sortStoriesNewestFirst(storyList));
    } catch (err: any) {
      setErrorMsg(`无法加载书架数据：${err.message || String(err)}`);
    }
  };

  useEffect(() => {
    eventQueue.startAutoFlush(4000);
    const unsub = eventQueue.onPendingChange(setPendingQueueCount);
    void loadInitialData();
    return unsub;
  }, []);

  useEffect(() => {
    if (activeChild) {
      void apiClient
        .listStories(activeChild.id)
        .then((list) => setStories(sortStoriesNewestFirst(list)))
        .catch(() => {});
    }
  }, [activeChild?.id]);

  const handleCreateChild = async (e: Event) => {
    e.preventDefault();
    if (!newChildName.trim()) return;
    try {
      const created = await apiClient.createChild({
        name: newChildName.trim(),
        avatar: 'minecraft-jesse',
        learning_stage: '学龄前/一年级'
      });
      setNewChildName('');
      await loadInitialData(created.id);
    } catch (err: any) {
      setErrorMsg(`创建儿童档案失败：${err.message || String(err)}`);
    }
  };

  const handleSaveProfile = async (e: Event) => {
    e.preventDefault();
    if (!activeChild) return;
    const name = profileName.trim();
    if (!name) {
      setProfileError('请填写读者姓名。');
      return;
    }
    if (!profileAvatar.trim()) {
      setProfileError('请选择或输入一个头像。');
      return;
    }
    setSavingProfile(true);
    setProfileError('');
    try {
      const updated = await apiClient.updateChildProfile(activeChild.id, {
        name,
        avatar: profileAvatar.trim()
      });
      setChildren((current) => current.map((kid) => kid.id === updated.id ? updated : kid));
      setActiveChild(updated);
      setShowProfileEditor(false);
    } catch (err: any) {
      setProfileError(`保存失败：${err.message || String(err)}`);
    } finally {
      setSavingProfile(false);
    }
  };

  const handleOpenStory = async (story: StorySummary, forceNew = false) => {
    try {
      setErrorMsg('');
      setOpeningStoryId(story.id);
      let readerChild = activeChild;
      if (!readerChild) {
        readerChild = await apiClient.createChild({
          name: '六六',
          avatar: 'minecraft-jesse',
          learning_stage: '学龄前/一年级'
        });
        setChildren((prev) => [...prev, readerChild!]);
        setActiveChild(readerChild);
      }

      const detail = await apiClient.getStoryVersion(story.id, story.latest_version_id);
      const sess = await apiClient.startOrResumeSession({
        child_id: readerChild.id,
        story_version_id: story.latest_version_id,
        mode: readingMode,
        pinyin_hint_enabled: showPinyinHint,
        force_new: forceNew
      });
      setActiveStoryDetail(detail);
      setActiveSession(sess);
    } catch (err: any) {
      setErrorMsg(`打开故事失败：${err.message || String(err)}`);
    } finally {
      setOpeningStoryId(null);
    }
  };

  if (showGuardian) {
    return (
      <GuardianPage
        activeChild={activeChild}
        onClose={() => {
          setShowGuardian(false);
          void loadInitialData(activeChild?.id);
        }}
        onChildDeleted={() => {
          setShowGuardian(false);
          void loadInitialData();
        }}
      />
    );
  }

  if (activeSession && activeStoryDetail) {
    return (
      <ReaderPage
        session={activeSession}
        story={activeStoryDetail}
        showPinyinHint={showPinyinHint}
        onExit={() => {
          setActiveSession(null);
          setActiveStoryDetail(null);
          void loadInitialData(activeChild?.id);
        }}
      />
    );
  }

  return (
    <div class="app-shell">
      <header class="app-header">
        <div class="brand">
          <span class="brand-logo">📖</span>
          <div>
            <h1>奇妙中文阅读屋</h1>
            <p class="subtitle">点字听音 · 趣味故事 · 自适应伴读</p>
          </div>
        </div>

        <div class="header-controls">
          <div class="queue-indicator" title="IndexedDB 离线事件队列">
            {pendingQueueCount > 0 ? `⏳ 待同步事件: ${pendingQueueCount}` : '✅ 数据已同步'}
          </div>
          <button
            type="button"
            class="btn-secondary"
            onClick={() => setShowGuardian(true)}
          >
            监护人工作台
          </button>
        </div>
      </header>

      {errorMsg && (
        <div class="guardian-alert guardian-alert-error" role="alert" style={{ marginBottom: '16px' }}>
          <span>⚠️ {errorMsg}</span>
          <button type="button" class="alert-close-btn" onClick={() => setErrorMsg('')}>✕</button>
        </div>
      )}

      <section class="profile-bar" aria-label="读者与阅读设置">
        <div class="child-switcher">
          {children.map((kid) => (
            <button
              key={kid.id}
              type="button"
              class={`child-chip ${activeChild?.id === kid.id ? 'active' : ''}`}
              onClick={() => setActiveChild(kid)}
            >
              <AvatarMark avatar={kid.avatar || 'minecraft-jesse'} />
              <span>{kid.name}</span>
            </button>
          ))}

          {activeChild && (
            <button
              type="button"
              class="btn-small profile-edit-trigger"
              onClick={() => {
                setProfileName(activeChild.name);
                setProfileAvatar(normalizeAvatar(activeChild.avatar || 'minecraft-jesse'));
                setProfileError('');
                setShowProfileEditor(true);
              }}
            >
              编辑当前档案
            </button>
          )}

          <form class="inline-add-child" onSubmit={handleCreateChild}>
            <input
              type="text"
              class="input-compact"
              placeholder="新增小读者..."
              aria-label="新增小读者姓名"
              value={newChildName}
              onInput={(e) => setNewChildName((e.target as HTMLInputElement).value)}
            />
            <button type="submit" class="btn-small">添加</button>
          </form>
        </div>

        <div class="mode-toggles">
          <button
            type="button"
            class={`mode-btn ${readingMode === 'solo' ? 'active' : ''}`}
            onClick={() => setReadingMode('solo')}
          >
            🧒 独立阅读
          </button>
          <button
            type="button"
            class={`mode-btn ${readingMode === 'accompanied' ? 'active' : ''}`}
            onClick={() => setReadingMode('accompanied')}
          >
            👨‍👧 家长陪读
          </button>
          <button
            type="button"
            class={`mode-btn ${showPinyinHint ? 'active' : ''}`}
            onClick={() => setShowPinyinHint((v) => !v)}
          >
            拼音提示：{showPinyinHint ? '开' : '关'}
          </button>
        </div>
      </section>

      <main class="story-grid" aria-label="故事书架（新书排最上面）">
        {sortedStories.map((st, idx) => {
          const isOpening = openingStoryId === st.id;
          const hasResume = (st.resume_sentence_index || 0) > 0 && st.resume_sentence_index < st.sentence_count;
          const storyAnim = buildStoryRewardAnimation(st as any);
          const isAnimUnlocked = Boolean(storyAnim && unlockedStoryIds.has(st.id));
          const hasCover = Boolean(st.cover_url && !failedCoverIds[st.id]);

          return (
            <article key={st.id} class="story-card">
              <button
                type="button"
                class="story-cover-btn"
                disabled={isOpening}
                onClick={() => void handleOpenStory(st, false)}
                aria-label={`打开《${st.title}》`}
              >
                <div class="story-cover-frame">
                  {hasCover ? (
                    <img
                      src={st.cover_url}
                      alt={`《${st.title}》封面`}
                      class="story-cover-img"
                      loading={idx < 2 ? 'eager' : 'lazy'}
                      decoding={idx < 2 ? 'sync' : 'async'}
                      fetchpriority={idx === 0 ? 'high' : 'auto'}
                      onError={() =>
                        setFailedCoverIds((prev) => (prev[st.id] ? prev : { ...prev, [st.id]: true }))
                      }
                    />
                  ) : (
                    <div class="story-cover-placeholder" aria-hidden="true">
                      <span class="story-cover-placeholder-icon">📖</span>
                      <span class="story-cover-placeholder-title">{st.title}</span>
                    </div>
                  )}
                  <div class="story-cover-badges">
                    <span class="story-card-badge">{st.theme || '趣味故事'}</span>
                    {idx === 0 && <span class="story-new-badge">新书</span>}
                  </div>
                </div>
              </button>

              <div class="story-card-body">
                <h2 class="story-card-title">{st.title}</h2>
                {st.description && (
                  <p class="story-card-desc">{st.description}</p>
                )}
                <div class="story-meta">
                  <span>共 {st.sentence_count} 页 · v{st.version_number}</span>
                  {st.review_char_count > 0 && (
                    <span class="recommend-tag">含 {st.review_char_count} 个复习字</span>
                  )}
                </div>
                <div class="story-actions">
                  <button
                    type="button"
                    class="btn-primary"
                    disabled={isOpening}
                    onClick={() => void handleOpenStory(st, false)}
                  >
                    {isOpening ? '打开中...' : hasResume ? `继续读（第 ${st.resume_sentence_index + 1} 页）` : '开始阅读'}
                  </button>
                  {hasResume && (
                    <button
                      type="button"
                      class="btn-secondary"
                      disabled={isOpening}
                      onClick={() => void handleOpenStory(st, true)}
                    >
                      从头读
                    </button>
                  )}
                  {isAnimUnlocked && storyAnim && (
                    <button
                      type="button"
                      class="btn-secondary"
                      onClick={() => setPlayingStoryAnim(storyAnim)}
                    >
                      🎬 看动画
                    </button>
                  )}
                </div>
              </div>
            </article>
          );
        })}
      </main>

      {/* 原生 <dialog>：单篇故事 1 对 1 专属动画播放器 */}
      <dialog
        ref={animDialogRef}
        class="reward-player-dialog"
        onClick={(e) => {
          if (e.target === animDialogRef.current) {
            setPlayingStoryAnim(null);
          }
        }}
        onCancel={() => setPlayingStoryAnim(null)}
      >
        {playingStoryAnim && (
          <div class="reward-player-sheet">
            <div class="settings-sheet-header">
              <strong>🎬 {playingStoryAnim.title}</strong>
              <button
                type="button"
                class="reader-icon-btn"
                onClick={() => setPlayingStoryAnim(null)}
                aria-label="关闭动画播放"
              >
                ✕
              </button>
            </div>

            {playingStoryAnimPlayback?.kind === 'image' ? (
              <img
                src={playingStoryAnimPlayback.src}
                alt={playingStoryAnim.title}
                class="reward-player-media"
                onError={() => setPlayingStoryAnim(null)}
              />
            ) : playingStoryAnimPlayback?.kind === 'youtube' ? (
              <YouTubeSegmentPlayer
                title={playingStoryAnim.title}
                src={playingStoryAnimPlayback.src}
                className="reward-player-media reward-player-embed"
              />
            ) : (
              <video
                src={playingStoryAnimPlayback?.src || playingStoryAnim.url}
                poster={playingStoryAnim.poster}
                class="reward-player-media"
                controls
                autoPlay
                playsInline
                onError={() => setPlayingStoryAnim(null)}
              />
            )}

            <button
              type="button"
              class="btn-page-next"
              style={{ width: '100%' }}
              onClick={() => setPlayingStoryAnim(null)}
            >
              看完啦，返回书架
            </button>
          </div>
        )}
      </dialog>

      <dialog
        ref={profileDialogRef}
        class="profile-editor-dialog"
        aria-labelledby="profile-editor-title"
        onClick={(e) => {
          if (e.target === profileDialogRef.current && !savingProfile) setShowProfileEditor(false);
        }}
        onCancel={(e) => {
          e.preventDefault();
          if (!savingProfile) setShowProfileEditor(false);
        }}
      >
        <form class="profile-editor-content" onSubmit={(e) => void handleSaveProfile(e)}>
          <h2 id="profile-editor-title">编辑读者档案</h2>
          <p class="profile-editor-note">只更新显示名称和头像，不会更改阅读或识字记录。</p>

          <label class="profile-editor-field">
            <span>读者姓名</span>
            <input
              class="input-field profile-editor-input"
              type="text"
              value={profileName}
              maxLength={50}
              autoComplete="name"
              onInput={(e) => setProfileName((e.target as HTMLInputElement).value)}
              required
            />
          </label>

          <fieldset class="profile-editor-field profile-avatar-fieldset">
            <legend>选择头像</legend>
            <div class="profile-avatar-options">
              {PROFILE_AVATARS.map((choice) => (
                <button
                  key={choice.value}
                  type="button"
                  class={`profile-avatar-option ${profileAvatar === choice.value ? 'selected' : ''}`}
                  aria-pressed={profileAvatar === choice.value}
                  onClick={() => setProfileAvatar(choice.value)}
                >
                  <AvatarMark avatar={choice.value} large />
                  <span>{choice.label}</span>
                </button>
              ))}
            </div>
            <label class="profile-editor-custom-avatar">
              <span>或输入表情 / 自定义头像标识</span>
              <input
                class="input-field profile-editor-input"
                type="text"
                value={PROFILE_AVATARS.some((choice) => choice.value === profileAvatar) ? '' : profileAvatar}
                placeholder="例如：🌈"
                maxLength={80}
                onInput={(e) => setProfileAvatar((e.target as HTMLInputElement).value)}
              />
            </label>
          </fieldset>

          {profileError && <p class="profile-editor-error" role="alert">{profileError}</p>}

          <div class="profile-editor-actions">
            <button type="button" class="btn-secondary" disabled={savingProfile} onClick={() => setShowProfileEditor(false)}>
              取消
            </button>
            <button type="submit" class="btn-primary" disabled={savingProfile}>
              {savingProfile ? '保存中…' : '保存档案'}
            </button>
          </div>
        </form>
      </dialog>
    </div>
  );
}

const rootEl = document.getElementById('app') || document.body.firstElementChild;
if (rootEl) {
  render(<App />, rootEl);
}
