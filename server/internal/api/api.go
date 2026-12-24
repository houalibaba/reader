package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"reader/server/internal/config"
	"reader/server/internal/content"
	"reader/server/internal/events"
	"reader/server/internal/jobs"
	"reader/server/internal/media"
	"reader/server/internal/updater"
)

type gistSyncStatus struct {
	Version    int64  `json:"version,omitempty"`
	SyncedAt   string `json:"synced_at,omitempty"`
	Success    bool   `json:"success"`
	Unchanged  bool   `json:"unchanged,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Attempts   int    `json:"attempts,omitempty"`
	Trigger    string `json:"trigger,omitempty"`
	Error      string `json:"error,omitempty"`
}

type readingQueryTextMetric struct {
	Text  string `json:"text"`
	Count int    `json:"count"`
}

type Server struct {
	cfg                     *config.Config
	db                      *sql.DB
	events                  *events.Service
	importer                *content.Importer
	jobs                    *jobs.Runner
	media                   *media.Handler
	webFS                   fs.FS
	updater                 *updater.Updater
	gistAPIBaseURL          string
	gistRawBaseURL          string
	allowLoopbackImageFetch bool
	promptAlgorithmVersion  string
	promptTemplateVersion   string

	gistSyncMu             sync.Mutex
	lastGistSyncVersion    int64
	lastGistSyncStatus     gistSyncStatus
	gistSyncBackoff        time.Duration
	storyAnimationWake     chan struct{}
	buildPromptPlanForSync func(context.Context, string, *childStoryPlanInputs) (*childStoryPlanResult, error)
}

const (
	// Bump these when the planning algorithm or static story prompt template changes.
	childStoryPromptAlgorithmVersion = "adaptive-plan-v1"
	childStoryPromptTemplateVersion  = "zh-reading-prompt-v1"
	defaultPromptSyncChildID         = "child_default_liuliu"
	gistPromptSyncStateKey           = "aa8591c33578eb903d881cd133ec8fc3:next_prompt.md"

	storyPromptTotalBudget         = 10
	storyPromptMaxReview           = 7
	storyPromptMaxObserve          = 4
	storyPromptMaxNew              = 6
	storyPromptReviewRepetitions   = 3
	storyPromptObserveRepetitions  = 2
	storyPromptFamiliarRepetitions = 1
	storyPromptReviewThreshold     = 0.78
)

var allowedProfileAvatars = map[string]struct{}{
	"minecraft-jesse": {}, "minecraft-petra": {}, "minecraft-axel": {}, "minecraft-olivia": {},
	"minecraft-lukas": {}, "minecraft-ivor": {}, "minecraft-gabriel": {}, "minecraft-soren": {},
	"minecraft-ellegaard": {}, "minecraft-magnus": {}, "minecraft-aiden": {}, "minecraft-steve": {},
	"minecraft-alex": {}, "minecraft-reuben": {}, "minecraft-creeper": {}, "minecraft-enderman": {},
	"minecraft-zombie": {}, "minecraft-ender-dragon": {}, "minecraft-wither-storm": {},
}

func isAllowedProfileAvatar(avatar string) bool {
	_, ok := allowedProfileAvatars[avatar]
	return ok
}

type gistPromptSyncState struct {
	InputHash      string
	InputStateJSON string
	BodyHash       string
	PromptBody     string
	Version        int64
	SyncedAt       string
}

type httpStatusError struct {
	statusCode int
	err        error
}

func (e *httpStatusError) Error() string { return e.err.Error() }
func (e *httpStatusError) Unwrap() error { return e.err }

func NewServer(cfg *config.Config, dbConn *sql.DB, webFS fs.FS) *Server {
	srv := &Server{
		cfg:                    cfg,
		db:                     dbConn,
		events:                 events.NewService(dbConn),
		importer:               content.NewImporter(dbConn, cfg.MediaDir(), cfg.TmpDir()),
		jobs:                   jobs.NewRunner(dbConn, cfg),
		media:                  media.NewHandler(cfg.MediaDir()),
		webFS:                  webFS,
		updater:                updater.New(cfg),
		promptAlgorithmVersion: childStoryPromptAlgorithmVersion,
		promptTemplateVersion:  childStoryPromptTemplateVersion,
		storyAnimationWake:     make(chan struct{}, 1),
	}
	go srv.precacheAllPublishedStories()
	srv.StartDailyStorySyncWorker()
	srv.StartDailyPromptSyncWorker()
	return srv
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/v1/health", s.handleHealth)
	mux.HandleFunc("/api/v1/tts", s.handleTTS)
	mux.HandleFunc("/api/v1/children", s.handleChildren)
	mux.HandleFunc("/api/v1/children/", s.handleChildSubroutes)
	mux.HandleFunc("/api/v1/stories", s.handleStories)
	mux.HandleFunc("/api/v1/stories/", s.handleStoryVersionDetail)
	mux.HandleFunc("/api/v1/sessions", s.handleSessions)
	mux.HandleFunc("/api/v1/sessions/", s.handleSessionEvents)
	mux.HandleFunc("/api/v1/admin/import", s.requireGuardianPIN(s.handleAdminImport))
	mux.HandleFunc("/api/v1/admin/quick-story", s.requireGuardianPIN(s.handleAdminQuickStory))
	mux.HandleFunc("/api/v1/admin/auto-generate-story", s.requireGuardianPIN(s.handleAdminAutoGenerateStory))
	mux.HandleFunc("/api/v1/admin/gist-pull", s.requireGuardianPIN(s.handleAdminGistPull))
	mux.HandleFunc("/api/v1/admin/gist-push-prompt", s.requireGuardianPIN(s.handleAdminGistPushPrompt))
	mux.HandleFunc("/api/v1/admin/export", s.requireGuardianPIN(s.handleAdminExport))
	mux.HandleFunc("/api/v1/admin/events/", s.requireGuardianPIN(s.handleAdminEventValidity))
	mux.HandleFunc("/api/v1/admin/polyphones/pending", s.requireGuardianPIN(s.handleAdminPendingPolyphones))
	mux.HandleFunc("/api/v1/admin/polyphones/confirm", s.requireGuardianPIN(s.handleAdminConfirmPolyphone))
	mux.HandleFunc("/api/v1/admin/sessions/", s.requireGuardianPIN(s.handleAdminReadingSessionSubroutes))
	mux.HandleFunc("/api/v1/admin/stories/", s.requireGuardianPIN(s.handleAdminStoriesSubroutes))
	mux.HandleFunc("/api/v1/admin/update/check", s.requireGuardianPIN(s.handleAdminUpdateCheck))
	mux.HandleFunc("/api/v1/admin/update/apply", s.requireGuardianPIN(s.handleAdminUpdateApply))

	mux.Handle("/media/", s.media)

	if s.webFS != nil {
		fileServer := http.FileServer(http.FS(s.webFS))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/")
			if path == "" {
				path = "index.html"
			}
			if _, err := fs.Stat(s.webFS, path); err != nil {
				r.URL.Path = "/"
			}
			fileServer.ServeHTTP(w, r)
		})
	}
	return mux
}

func newID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) requireGuardianPIN(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pin := strings.TrimSpace(r.Header.Get("X-Guardian-Pin"))
		if pin == "" {
			pin = strings.TrimSpace(r.URL.Query().Get("pin"))
		}
		expectedPin := ""
		if s.cfg != nil {
			expectedPin = strings.TrimSpace(s.cfg.GuardianPin)
		}
		if expectedPin == "" || pin != expectedPin {
			writeError(w, http.StatusUnauthorized, "invalid guardian PIN")
			return
		}
		next(w, r)
	}
}

type pendingPolyphoneTokenDTO struct {
	TokenID         string `json:"token_id"`
	StoryID         string `json:"story_id"`
	StoryTitle      string `json:"story_title"`
	VersionID       string `json:"version_id"`
	VersionNumber   int    `json:"version_number"`
	SentenceID      string `json:"sentence_id"`
	SentenceIndex   int    `json:"sentence_index"`
	SentenceText    string `json:"sentence_text"`
	TokenIndex      int    `json:"token_index"`
	Character       string `json:"character"`
	Pinyin          string `json:"pinyin"`
	Word            string `json:"word"`
	ProofreadStatus string `json:"proofread_status"`
}

func (s *Server) handleAdminPendingPolyphones(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 500 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 500")
			return
		}
		limit = parsed
	}
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "offset must be a non-negative integer")
			return
		}
		offset = parsed
	}

	rows, err := s.db.QueryContext(r.Context(), `
		SELECT st.id, s.id, s.title, sv.id, sv.version_number,
		       ss.id, ss.sequence_index, ss.text, st.token_index,
		       st.character, st.pinyin, st.word
		FROM sentence_tokens st
		JOIN story_sentences ss ON ss.id = st.sentence_id
		JOIN story_versions sv ON sv.id = ss.version_id
		JOIN stories s ON s.id = sv.story_id
		WHERE st.is_polyphone = 1 AND st.proofread_status = 'pending'
		ORDER BY s.title COLLATE NOCASE, sv.version_number DESC, ss.sequence_index, st.token_index
		LIMIT ? OFFSET ?
	`, limit+1, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = rows.Close() }()

	items := make([]pendingPolyphoneTokenDTO, 0, limit+1)
	for rows.Next() {
		var item pendingPolyphoneTokenDTO
		if err := rows.Scan(
			&item.TokenID, &item.StoryID, &item.StoryTitle, &item.VersionID, &item.VersionNumber,
			&item.SentenceID, &item.SentenceIndex, &item.SentenceText, &item.TokenIndex,
			&item.Character, &item.Pinyin, &item.Word,
		); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		item.ProofreadStatus = "pending"
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":    items,
		"limit":    limit,
		"offset":   offset,
		"has_more": hasMore,
	})
}

func (s *Server) handleAdminConfirmPolyphone(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var req struct {
		TokenID string `json:"token_id"`
		Pinyin  string `json:"pinyin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	req.TokenID = strings.TrimSpace(req.TokenID)
	req.Pinyin = strings.TrimSpace(req.Pinyin)
	if req.TokenID == "" || !validPinyinReading(req.Pinyin) {
		writeError(w, http.StatusBadRequest, "token_id and a valid single-syllable pinyin reading are required")
		return
	}

	result, err := s.db.ExecContext(r.Context(), `
		UPDATE sentence_tokens
		SET pinyin = ?, proofread_status = 'verified'
		WHERE id = ? AND is_polyphone = 1 AND proofread_status = 'pending'
	`, req.Pinyin, req.TokenID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	updated, err := result.RowsAffected()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if updated == 0 {
		writeError(w, http.StatusNotFound, "pending polyphone token not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"token_id":         req.TokenID,
		"pinyin":           req.Pinyin,
		"proofread_status": "verified",
	})
}

func validPinyinReading(reading string) bool {
	runes := []rune(reading)
	if len(runes) == 0 || len(runes) > 24 {
		return false
	}
	for _, r := range runes {
		if unicode.In(r, unicode.Latin) || (r >= '1' && r <= '5') {
			continue
		}
		return false
	}
	return true
}

// verifyStorageWritable 运行时严格复查外接盘挂载标记与可用空间（fail-closed），
// 防止外接盘运行中掉线或空间检查失败时误写入路由器闪存。
func (s *Server) verifyStorageWritable() (int, error) {
	if s.cfg == nil {
		return http.StatusServiceUnavailable, errors.New("server config unavailable")
	}
	if err := s.cfg.VerifyDiskMount(); err != nil {
		return http.StatusServiceUnavailable, fmt.Errorf("external storage unavailable: %w", err)
	}
	freeMB, ok, err := s.cfg.CheckFreeDiskMB()
	if err != nil {
		return http.StatusServiceUnavailable, fmt.Errorf("disk space check failed: %w", err)
	}
	if !ok {
		return http.StatusInsufficientStorage, fmt.Errorf(
			"free disk space (%d MB) is below minimum required (%d MB)",
			freeMB, s.cfg.MinFreeDiskMB,
		)
	}
	return http.StatusOK, nil
}

// verifyDiskMountedOnly 运行时仅复查外接盘挂载（供删除接口使用，避免磁盘满时无法删除释放空间）。
func (s *Server) verifyDiskMountedOnly() (int, error) {
	if s.cfg == nil {
		return http.StatusServiceUnavailable, errors.New("server config unavailable")
	}
	if err := s.cfg.VerifyDiskMount(); err != nil {
		return http.StatusServiceUnavailable, fmt.Errorf("external storage unavailable: %w", err)
	}
	return http.StatusOK, nil
}

// maxUploadBytes 严格遵守配置中的 UploadMaxMB（仅在未配置或 <=0 时使用默认 200MB）
func (s *Server) maxUploadBytes() int64 {
	if s.cfg != nil && s.cfg.UploadMaxMB > 0 {
		return s.cfg.UploadMaxMB * 1024 * 1024
	}
	return 200 * 1024 * 1024
}

func isMaxBytesErr(err error) bool {
	if err == nil {
		return false
	}
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "request body too large")
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	freeMB, ok, err := s.cfg.CheckFreeDiskMB()
	diskErr := ""
	if err != nil {
		diskErr = err.Error()
	}
	s.gistSyncMu.Lock()
	gistStatus := s.lastGistSyncStatus
	s.gistSyncMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"status":           "ok",
		"version":          updater.CurrentVersion,
		"arch":             runtime.GOOS + "/" + runtime.GOARCH,
		"free_disk_mb":     freeMB,
		"disk_space_ok":    ok,
		"min_free_disk_mb": s.cfg.MinFreeDiskMB,
		"disk_error":       diskErr,
		"gist_sync":        gistStatus,
	})
}

func (s *Server) handleChildren(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rows, err := s.db.QueryContext(r.Context(), `
			SELECT id, name, COALESCE(avatar, ''), COALESCE(learning_stage, ''), created_at
			FROM children ORDER BY created_at ASC
		`)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer func() { _ = rows.Close() }()

		type childDTO struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Avatar        string `json:"avatar"`
			LearningStage string `json:"learning_stage"`
			CreatedAt     string `json:"created_at"`
		}
		list := []childDTO{}
		for rows.Next() {
			var c childDTO
			if err := rows.Scan(&c.ID, &c.Name, &c.Avatar, &c.LearningStage, &c.CreatedAt); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			list = append(list, c)
		}
		writeJSON(w, http.StatusOK, map[string]any{"children": list})

	case http.MethodPost:
		var req struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Avatar        string `json:"avatar"`
			Pin           string `json:"pin"`
			LearningStage string `json:"learning_stage"`
			PriorSource   string `json:"prior_source"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json body")
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Name == "" {
			writeError(w, http.StatusBadRequest, "name is required")
			return
		}
		if req.ID == "" {
			req.ID = newID("child")
		}
		if req.Avatar == "" {
			req.Avatar = "minecraft-jesse"
		}
		if !isAllowedProfileAvatar(req.Avatar) {
			writeError(w, http.StatusBadRequest, "avatar must be a built-in Minecraft character")
			return
		}
		now := time.Now().UTC().Format(time.RFC3339)
		_, err := s.db.ExecContext(r.Context(), `
			INSERT INTO children (id, name, avatar, pin, learning_stage, prior_source, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, req.ID, req.Name, req.Avatar, req.Pin, req.LearningStage, req.PriorSource, now, now)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"id":             req.ID,
			"name":           req.Name,
			"avatar":         req.Avatar,
			"learning_stage": req.LearningStage,
			"created_at":     now,
		})

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleChildSubroutes(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/children/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusNotFound, "child id required")
		return
	}
	childID := parts[0]
	if len(parts) == 1 && r.Method == http.MethodPatch {
		var req struct {
			Name   string `json:"name"`
			Avatar string `json:"avatar"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json body")
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		req.Avatar = strings.TrimSpace(req.Avatar)
		if req.Name == "" || req.Avatar == "" {
			writeError(w, http.StatusBadRequest, "name and avatar are required")
			return
		}
		if len([]rune(req.Name)) > 50 || len([]rune(req.Avatar)) > 80 {
			writeError(w, http.StatusBadRequest, "name or avatar is too long")
			return
		}
		if !isAllowedProfileAvatar(req.Avatar) {
			writeError(w, http.StatusBadRequest, "avatar must be a built-in Minecraft character")
			return
		}
		if _, err := s.db.ExecContext(r.Context(), `
			UPDATE children SET name = ?, avatar = ?, updated_at = ? WHERE id = ?
		`, req.Name, req.Avatar, time.Now().UTC().Format(time.RFC3339), childID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		var profile struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Avatar        string `json:"avatar"`
			LearningStage string `json:"learning_stage"`
			CreatedAt     string `json:"created_at"`
		}
		if err := s.db.QueryRowContext(r.Context(), `
			SELECT id, name, COALESCE(avatar, ''), COALESCE(learning_stage, ''), created_at
			FROM children WHERE id = ?
		`, childID).Scan(&profile.ID, &profile.Name, &profile.Avatar, &profile.LearningStage, &profile.CreatedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusNotFound, "child not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, profile)
		return
	}

	if len(parts) == 1 && r.Method == http.MethodDelete {
		s.requireGuardianPIN(func(w http.ResponseWriter, r *http.Request) {
			res, err := s.db.ExecContext(r.Context(), "DELETE FROM children WHERE id = ?", childID)
			if err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			aff, _ := res.RowsAffected()
			if aff == 0 {
				writeError(w, http.StatusNotFound, "child not found")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"deleted": childID})
		})(w, r)
		return
	}

	if len(parts) == 2 && parts[1] == "vocabulary" && r.Method == http.MethodGet {
		stats, err := s.queryChildVocabularyStats(r.Context(), childID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"child_id": childID, "vocabulary": stats})
		return
	}

	if len(parts) == 2 && parts[1] == "story-plan" && r.Method == http.MethodGet {
		s.handleChildStoryPlan(w, r, childID)
		return
	}

	if len(parts) == 2 && parts[1] == "history" && r.Method == http.MethodGet {
		rows, err := s.db.QueryContext(r.Context(), `
			SELECT rs.id, rs.story_version_id, s.title, rs.mode, rs.status, COALESCE(rs.end_reason, ''),
			       rs.current_sentence_index, rs.started_at, COALESCE(rs.ended_at, '')
			FROM reading_sessions rs
			JOIN story_versions sv ON rs.story_version_id = sv.id
			JOIN stories s ON sv.story_id = s.id
			WHERE rs.child_id = ?
			ORDER BY rs.started_at DESC
		`, childID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer func() { _ = rows.Close() }()

		type historyItem struct {
			SessionID            string `json:"session_id"`
			StoryVersionID       string `json:"story_version_id"`
			StoryTitle           string `json:"story_title"`
			Mode                 string `json:"mode"`
			Status               string `json:"status"`
			EndReason            string `json:"end_reason"`
			CurrentSentenceIndex int    `json:"current_sentence_index"`
			StartedAt            string `json:"started_at"`
			EndedAt              string `json:"ended_at"`
		}
		history := []historyItem{}
		for rows.Next() {
			var h historyItem
			if err := rows.Scan(&h.SessionID, &h.StoryVersionID, &h.StoryTitle, &h.Mode, &h.Status, &h.EndReason, &h.CurrentSentenceIndex, &h.StartedAt, &h.EndedAt); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			history = append(history, h)
		}
		writeJSON(w, http.StatusOK, map[string]any{"child_id": childID, "sessions": history})
		return
	}

	if len(parts) == 2 && parts[1] == "animation-views" {
		s.handleChildAnimationViews(w, r, childID)
		return
	}

	writeError(w, http.StatusNotFound, "not found")
}

func (s *Server) handleChildAnimationViews(w http.ResponseWriter, r *http.Request, childID string) {
	switch r.Method {
	case http.MethodGet:
		rows, err := s.db.QueryContext(r.Context(), `
			SELECT v.id, v.story_id, s.title, v.media_type, v.started_at, v.ended_at,
			       v.watched_seconds, v.completed
			FROM story_animation_views v
			JOIN stories s ON s.id = v.story_id
			WHERE v.child_id = ?
			ORDER BY v.started_at DESC
			LIMIT 100
		`, childID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		defer func() { _ = rows.Close() }()

		type animationView struct {
			ID             string `json:"id"`
			StoryID        string `json:"story_id"`
			StoryTitle     string `json:"story_title"`
			MediaType      string `json:"media_type"`
			StartedAt      string `json:"started_at"`
			EndedAt        string `json:"ended_at"`
			WatchedSeconds int    `json:"watched_seconds"`
			Completed      bool   `json:"completed"`
		}
		views := []animationView{}
		for rows.Next() {
			var view animationView
			var completed int
			if err := rows.Scan(&view.ID, &view.StoryID, &view.StoryTitle, &view.MediaType, &view.StartedAt, &view.EndedAt, &view.WatchedSeconds, &completed); err != nil {
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			view.Completed = completed != 0
			views = append(views, view)
		}
		if err := rows.Err(); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"child_id": childID, "views": views})

	case http.MethodPost:
		var req struct {
			StoryID        string `json:"story_id"`
			MediaType      string `json:"media_type"`
			StartedAt      string `json:"started_at"`
			WatchedSeconds int    `json:"watched_seconds"`
			Completed      bool   `json:"completed"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json body")
			return
		}
		req.StoryID = strings.TrimSpace(req.StoryID)
		if req.StoryID == "" || (req.MediaType != "video" && req.MediaType != "youtube" && req.MediaType != "image") {
			writeError(w, http.StatusBadRequest, "story_id and a valid media_type are required")
			return
		}
		if req.WatchedSeconds < 0 || req.WatchedSeconds > 86400 {
			writeError(w, http.StatusBadRequest, "watched_seconds is out of range")
			return
		}
		startedAt, err := time.Parse(time.RFC3339Nano, req.StartedAt)
		if err != nil {
			writeError(w, http.StatusBadRequest, "started_at must be an RFC3339 timestamp")
			return
		}
		var childExists, storyExists int
		if err := s.db.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM children WHERE id = ?)`, childID).Scan(&childExists); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if childExists == 0 {
			writeError(w, http.StatusNotFound, "child not found")
			return
		}
		if err := s.db.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM stories WHERE id = ?)`, req.StoryID).Scan(&storyExists); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if storyExists == 0 {
			writeError(w, http.StatusNotFound, "story not found")
			return
		}
		now := time.Now().UTC()
		id := newID("animation-view")
		completed := 0
		if req.Completed {
			completed = 1
		}
		_, err = s.db.ExecContext(r.Context(), `
				INSERT INTO story_animation_views (id, child_id, story_id, media_type, started_at, ended_at, watched_seconds, completed)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`, id, childID, req.StoryID, req.MediaType, startedAt.UTC().Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), req.WatchedSeconds, completed)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"id": id, "started_at": startedAt.UTC().Format(time.RFC3339Nano), "ended_at": now.Format(time.RFC3339Nano)})

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

type planTarget struct {
	Character         string   `json:"character"`
	Pinyin            string   `json:"pinyin"`
	HelpCount         int      `json:"help_count"`
	ExposureCount     int      `json:"exposure_count"`
	RecommendedWords  []string `json:"recommended_words"`
	TargetRepetitions int      `json:"target_repetitions"`
	RetentionPct      int      `json:"retention_pct,omitempty"`
	ForgettingStage   string   `json:"forgetting_stage,omitempty"`
	Urgency           float64  `json:"urgency,omitempty"`
	Reason            string   `json:"reason"`
}

type childStoryPlanResult struct {
	ChildID               string                `json:"child_id"`
	Summary               map[string]any        `json:"summary"`
	ReadingScience        map[string]any        `json:"reading_science"`
	AvailableThemes       []content.ThemePreset `json:"available_themes"`
	ReviewTargets         []planTarget          `json:"review_targets"`
	ObserveTargets        []planTarget          `json:"observe_targets"`
	FamiliarAnchors       []planTarget          `json:"familiar_anchors"`
	NewCandidates         []planTarget          `json:"new_candidates"`
	StoryGenerationPrompt string                `json:"story_generation_prompt"`
}

type childStoryPlanInputs struct {
	Vocabulary       []childVocabStat
	UnreadStoryChars map[string]bool
	Now              time.Time
}

type promptGenerationSettings struct {
	ReadingDurationMinutes int    `json:"reading_duration_minutes"`
	TargetCharsMin         int    `json:"target_chars_min"`
	TargetCharsMax         int    `json:"target_chars_max"`
	TargetSentencesMin     int    `json:"target_sentences_min"`
	TargetSentencesMax     int    `json:"target_sentences_max"`
	CharsPerSentenceMin    int    `json:"chars_per_sentence_min"`
	CharsPerSentenceMax    int    `json:"chars_per_sentence_max"`
	MasteredRatioMin       int    `json:"mastered_ratio_min"`
	MasteredRatioMax       int    `json:"mastered_ratio_max"`
	UnfamiliarRatioMin     int    `json:"unfamiliar_ratio_min"`
	UnfamiliarRatioMax     int    `json:"unfamiliar_ratio_max"`
	TotalTargetBudget      int    `json:"total_target_budget"`
	MaxReviewTargets       int    `json:"max_review_targets"`
	MaxObserveTargets      int    `json:"max_observe_targets"`
	MaxNewCandidates       int    `json:"max_new_candidates"`
	ReviewRepetitions      int    `json:"review_repetitions"`
	ObserveRepetitions     int    `json:"observe_repetitions"`
	FamiliarRepetitions    int    `json:"familiar_repetitions"`
	ReviewThresholdPct     int    `json:"review_threshold_pct"`
	ScaffoldWords          string `json:"scaffold_words"`
	StarterPoolHash        string `json:"starter_pool_hash"`
}

type promptVocabularyFingerprint struct {
	Character         string   `json:"character"`
	Pinyin            string   `json:"pinyin"`
	Category          string   `json:"category"`
	TargetRepetitions int      `json:"target_repetitions"`
	RetentionPct      int      `json:"retention_pct"`
	ForgettingStage   string   `json:"forgetting_stage"`
	RecommendedWords  []string `json:"recommended_words"`
	Priority          int      `json:"priority"`
}

const foundationalScaffoldWords = "的、一、是、在、有、和、小熊、六六、我、你、他、她、它、们、这、那、来、到、去、走、看、见、说、听、想、要、会、能、可、以、好、大、小、多、少、上、下、里、外、前、后、左、右、中、天、地、人、手、心、开、关、高、兴、快、乐、平、安、朋、友"

func parseSQLiteTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func isSingleHanChar(s string) bool {
	runes := []rune(strings.TrimSpace(s))
	return len(runes) == 1 && unicode.Is(unicode.Han, runes[0])
}

func computeForgettingMetrics(expCount, helpedViews, helpCount, postHelpUnhelped int, lastHelp, lastSeen string, now time.Time) (float64, int, float64, string, bool) {
	if expCount < 1 {
		expCount = 1
	}
	unhelped := expCount - helpedViews
	if unhelped < 0 {
		unhelped = 0
	}
	if postHelpUnhelped < 0 {
		postHelpUnhelped = 0
	}

	// 取 last_seen_at 与 last_help_at 中较新的时间作为遗忘曲线间隔起点，
	// 避免历史曾求助过的字在最新独立阅读后仍按旧求助时间持续衰减。
	elapsedHours := 4.0
	if helpCount > 0 && postHelpUnhelped == 0 {
		elapsedHours = 12.0
	}
	var latestT time.Time
	hasLatest := false
	if t, ok := parseSQLiteTime(lastSeen); ok {
		latestT = t
		hasLatest = true
	}
	if t, ok := parseSQLiteTime(lastHelp); ok {
		if !hasLatest || t.After(latestT) {
			latestT = t
			hasLatest = true
		}
	}
	if hasLatest {
		if h := now.Sub(latestT).Hours(); h > 0.25 {
			elapsedHours = h
		} else {
			elapsedHours = 0.25
		}
	}

	// 历史求助惩罚随“上次求助后的独立无求助阅读次数”衰减；
	// 后续独立读对 >= 3 次则从高频求助状态“毕业”，回归正常艾宾浩斯遗忘曲线周期复习。
	graduated := helpCount > 0 && postHelpUnhelped >= 3
	effectiveHelp := 0.0
	if helpCount > 0 {
		effectiveHelp = float64(helpCount) / (1.0 + 0.75*float64(postHelpUnhelped))
		if graduated && effectiveHelp > 0.5 {
			effectiveHelp = 0.5
		}
	}

	uCap := unhelped
	if uCap > 6 {
		uCap = 6
	}
	stability := (18.0 * math.Pow(2.2, float64(uCap))) / (1.0 + 0.85*effectiveHelp)
	if stability < 1.0 {
		stability = 1.0
	}
	retention := math.Exp(-elapsedHours / stability)

	activeNeedsSupport := !graduated && effectiveHelp > 2.0
	if activeNeedsSupport {
		capR := 0.45 / (1.0 + 0.15*(effectiveHelp-2.0))
		if retention > capR {
			retention = capR
		}
	} else if expCount < 3 && unhelped < 2 {
		if retention > 0.72 {
			retention = 0.72
		}
	}

	retPct := int(math.Round(retention * 100))
	if retPct < 5 {
		retPct = 5
	}
	if retPct > 99 {
		retPct = 99
	}

	urgency := (1.0 - retention) + 0.25*effectiveHelp
	if expCount < 3 {
		urgency += 0.20
	}

	var stage string
	switch {
	case activeNeedsSupport:
		stage = fmt.Sprintf("高频求助易错期（累计求助 %d 次，记忆保留率 %d%%）", helpCount, retPct)
	case retention < 0.60:
		stage = fmt.Sprintf("艾宾浩斯遗忘临界期（记忆保留率 %d%%）", retPct)
	case expCount < 3:
		stage = fmt.Sprintf("艾宾浩斯初次巩固期（独立曝光 %d 次，保留率 %d%%）", expCount, retPct)
	case retention < 0.78:
		stage = fmt.Sprintf("艾宾浩斯周期复习节点（记忆保留率 %d%%）", retPct)
	default:
		stage = fmt.Sprintf("已稳固掌握（记忆保留率 %d%%）", retPct)
	}
	return retention, retPct, urgency, stage, activeNeedsSupport
}

var gradedStarterPool = []struct{ Ch, Py, Word string }{
	{"水", "shuǐ", "河水"}, {"火", "huǒ", "火把"}, {"山", "shān", "高山"}, {"木", "mù", "木桥"},
	{"日", "rì", "日出"}, {"月", "yuè", "月亮"}, {"大", "dà", "大家"}, {"小", "xiǎo", "小熊"},
	{"上", "shàng", "上面"}, {"下", "xià", "下面"}, {"左", "zuǒ", "左边"}, {"右", "yòu", "右边"},
	{"风", "fēng", "春风"}, {"雨", "yǔ", "大雨"}, {"花", "huā", "花朵"}, {"草", "cǎo", "青草"},
	{"鸟", "niǎo", "小鸟"}, {"鱼", "yú", "小鱼"}, {"石", "shí", "石头"}, {"光", "guāng", "星光"},
	{"桥", "qiáo", "木桥"}, {"林", "lín", "森林"}, {"灯", "dēng", "红灯"}, {"宝", "bǎo", "宝石"},
	{"船", "chuán", "飞船"}, {"海", "hǎi", "大海"}, {"星", "xīng", "星星"}, {"云", "yún", "白云"},
	{"路", "lù", "小路"}, {"家", "jiā", "回家"}, {"土", "tǔ", "泥土"}, {"田", "tián", "田野"},
	{"河", "hé", "小河"}, {"江", "jiāng", "江水"}, {"湖", "hú", "湖面"}, {"泉", "quán", "泉水"},
	{"雪", "xuě", "白雪"}, {"雷", "léi", "雷声"}, {"电", "diàn", "闪电"}, {"虹", "hóng", "彩虹"},
	{"口", "kǒu", "门口"}, {"耳", "ěr", "耳朵"}, {"目", "mù", "目光"}, {"手", "shǒu", "双手"},
	{"足", "zú", "足球"}, {"头", "tóu", "石头"}, {"发", "fà", "头发"}, {"牙", "yá", "牙齿"},
	{"心", "xīn", "开心"}, {"力", "lì", "力气"}, {"气", "qì", "空气"}, {"声", "shēng", "声音"},
	{"爸", "bà", "爸爸"}, {"妈", "mā", "妈妈"}, {"爷", "yé", "爷爷"}, {"奶", "nǎi", "奶奶"},
	{"哥", "gē", "哥哥"}, {"姐", "jiě", "姐姐"}, {"弟", "dì", "弟弟"}, {"妹", "mèi", "妹妹"},
	{"友", "yǒu", "朋友"}, {"师", "shī", "老师"}, {"生", "shēng", "学生"}, {"王", "wáng", "国王"},
	{"主", "zhǔ", "公主"}, {"士", "shì", "勇士"}, {"队", "duì", "队长"}, {"伴", "bàn", "伙伴"},
	{"门", "mén", "大门"}, {"窗", "chuāng", "窗户"}, {"房", "fáng", "房子"}, {"屋", "wū", "木屋"},
	{"床", "chuáng", "小床"}, {"桌", "zhuō", "桌子"}, {"椅", "yǐ", "椅子"}, {"书", "shū", "看书"},
	{"笔", "bǐ", "画笔"}, {"纸", "zhǐ", "白纸"}, {"包", "bāo", "书包"}, {"衣", "yī", "衣服"},
	{"帽", "mào", "帽子"}, {"鞋", "xié", "鞋子"}, {"伞", "sǎn", "雨伞"}, {"钟", "zhōng", "时钟"},
	{"镜", "jìng", "镜子"}, {"箱", "xiāng", "宝箱"}, {"钥", "yào", "钥匙"}, {"匙", "shi", "钥匙"},
	{"锁", "suǒ", "门锁"}, {"梯", "tī", "梯子"}, {"走", "zǒu", "行走"}, {"跑", "pǎo", "奔跑"},
	{"跳", "tiào", "跳高"}, {"飞", "fēi", "飞翔"}, {"游", "yóu", "游泳"}, {"爬", "pá", "爬山"},
	{"站", "zhàn", "站立"}, {"坐", "zuò", "坐下"}, {"躺", "tǎng", "躺下"}, {"睡", "shuì", "睡觉"},
	{"醒", "xǐng", "醒来"}, {"起", "qǐ", "起床"}, {"吃", "chī", "吃饭"}, {"喝", "hē", "喝水"},
	{"吹", "chuī", "吹风"}, {"吸", "xī", "呼吸"}, {"笑", "xiào", "微笑"}, {"哭", "kū", "哭泣"},
	{"喊", "hǎn", "大喊"}, {"叫", "jiào", "叫声"}, {"唱", "chàng", "唱歌"}, {"问", "wèn", "提问"},
	{"答", "dá", "回答"}, {"讲", "jiǎng", "讲故事"}, {"读", "dú", "读书"}, {"写", "xiě", "写字"},
	{"画", "huà", "画画"}, {"算", "suàn", "计算"}, {"看", "kàn", "看见"}, {"望", "wàng", "遥望"},
	{"盯", "dīng", "盯着"}, {"找", "zhǎo", "寻找"}, {"寻", "xún", "寻宝"}, {"藏", "cáng", "躲藏"},
	{"躲", "duǒ", "躲避"}, {"追", "zhuī", "追赶"}, {"逃", "táo", "逃跑"}, {"抓", "zhuā", "抓住"},
	{"拿", "ná", "拿着"}, {"抱", "bào", "拥抱"}, {"背", "bēi", "背着"}, {"扛", "káng", "扛起"},
	{"推", "tuī", "推开"}, {"拉", "lā", "拉手"}, {"举", "jǔ", "举起"}, {"放", "fàng", "放下"},
	{"扔", "rēng", "扔掉"}, {"接", "jiē", "接住"}, {"敲", "qiāo", "敲门"}, {"打", "dǎ", "打开"},
	{"拍", "pāi", "拍手"}, {"挖", "wā", "挖洞"}, {"砍", "kǎn", "砍树"}, {"种", "zhòng", "种树"},
	{"浇", "jiāo", "浇水"}, {"摘", "zhāi", "摘果"}, {"修", "xiū", "修理"}, {"建", "jiàn", "建造"},
	{"搭", "dā", "搭桥"}, {"造", "zào", "制造"}, {"亮", "liàng", "点亮"}, {"灭", "miè", "熄灭"},
	{"烧", "shāo", "燃烧"}, {"烤", "kǎo", "烤火"}, {"洗", "xǐ", "洗手"}, {"扫", "sǎo", "打扫"},
	{"帮", "bāng", "帮忙"}, {"助", "zhù", "帮助"}, {"救", "jiù", "营救"}, {"护", "hù", "保护"},
	{"红", "hóng", "红花"}, {"黄", "huáng", "金黄"}, {"蓝", "lán", "蔚蓝"}, {"绿", "lǜ", "绿叶"},
	{"白", "bái", "白云"}, {"黑", "hēi", "黑夜"}, {"金", "jīn", "金色"}, {"银", "yín", "银河"},
	{"彩", "cǎi", "彩色"}, {"明", "míng", "光明"}, {"暗", "àn", "黑暗"}, {"清", "qīng", "清澈"},
	{"净", "jìng", "干净"}, {"美", "měi", "美丽"}, {"丽", "lì", "美丽"}, {"香", "xiāng", "花香"},
	{"甜", "tián", "香甜"}, {"酸", "suān", "酸甜"}, {"苦", "kǔ", "辛苦"}, {"辣", "là", "火辣"},
	{"冷", "lěng", "寒冷"}, {"热", "rè", "炎热"}, {"暖", "nuǎn", "温暖"}, {"凉", "liáng", "清凉"},
	{"温", "wēn", "温和"}, {"柔", "róu", "柔和"}, {"软", "ruǎn", "柔软"}, {"硬", "yìng", "坚硬"},
	{"轻", "qīng", "轻松"}, {"重", "zhòng", "沉重"}, {"快", "kuài", "快乐"}, {"慢", "màn", "慢慢"},
	{"早", "zǎo", "早上"}, {"晚", "wǎn", "夜晚"}, {"新", "xīn", "新鲜"}, {"旧", "jiù", "破旧"},
	{"高", "gāo", "高兴"}, {"低", "dī", "低头"}, {"长", "cháng", "长路"}, {"短", "duǎn", "短小"},
	{"宽", "kuān", "宽广"}, {"窄", "zhǎi", "狭窄"}, {"深", "shēn", "深山"}, {"浅", "qiǎn", "浅水"},
	{"远", "yuǎn", "远方"}, {"近", "jìn", "附近"}, {"圆", "yuán", "圆月"}, {"方", "fāng", "方块"},
	{"尖", "jiān", "尖尖"}, {"平", "píng", "平安"}, {"稳", "wěn", "稳稳"}, {"险", "xiǎn", "危险"},
	{"勇", "yǒng", "勇敢"}, {"敢", "gǎn", "勇敢"}, {"奇", "qí", "奇怪"}, {"牛", "niú", "小牛"},
	{"羊", "yáng", "山羊"}, {"马", "mǎ", "小马"}, {"猪", "zhū", "小猪"}, {"狗", "gǒu", "小狗"},
	{"猫", "māo", "小猫"}, {"兔", "tù", "白兔"}, {"熊", "xióng", "小熊"}, {"虎", "hǔ", "老虎"},
	{"狮", "shī", "狮子"}, {"象", "xiàng", "大象"}, {"猴", "hóu", "猴子"}, {"鹿", "lù", "小鹿"},
	{"狼", "láng", "大狼"}, {"狐", "hú", "狐狸"}, {"狸", "li", "狐狸"}, {"鸭", "yā", "小鸭"},
	{"鹅", "é", "白鹅"}, {"鸡", "jī", "小鸡"}, {"鹰", "yīng", "老鹰"}, {"蛙", "wā", "青蛙"},
	{"龟", "guī", "乌龟"}, {"蛇", "shé", "小蛇"}, {"龙", "lóng", "恐龙"}, {"虫", "chóng", "小虫"},
	{"蜂", "fēng", "蜜蜂"}, {"蝶", "dié", "蝴蝶"}, {"蚁", "yǐ", "蚂蚁"}, {"虾", "xiā", "小虾"},
	{"蟹", "xiè", "螃蟹"}, {"贝", "bèi", "贝壳"}, {"壳", "ké", "贝壳"}, {"树", "shù", "大树"},
	{"叶", "yè", "树叶"}, {"根", "gēn", "树根"}, {"枝", "zhī", "树枝"}, {"竹", "zhú", "竹子"},
	{"松", "sōng", "松树"}, {"柳", "liǔ", "柳树"}, {"桃", "táo", "桃子"}, {"果", "guǒ", "果子"},
	{"瓜", "guā", "西瓜"}, {"豆", "dòu", "豆子"}, {"米", "mǐ", "大米"}, {"麦", "mài", "小麦"},
	{"面", "miàn", "面包"}, {"糖", "táng", "糖果"}, {"奶", "nǎi", "牛奶"}, {"蛋", "dàn", "鸡蛋"},
	{"肉", "ròu", "烤肉"}, {"块", "kuài", "方块"}, {"矿", "kuàng", "矿石"}, {"洞", "dòng", "山洞"},
	{"穴", "xué", "洞穴"}, {"岩", "yán", "岩石"}, {"浆", "jiāng", "岩浆"}, {"沙", "shā", "沙滩"},
	{"泥", "ní", "泥巴"}, {"铁", "tiě", "铁剑"}, {"铜", "tóng", "铜门"}, {"钻", "zuàn", "钻石"},
	{"玉", "yù", "美玉"}, {"剑", "jiàn", "宝剑"}, {"盾", "dùn", "盾牌"}, {"弓", "gōng", "弓箭"},
	{"箭", "jiàn", "射箭"}, {"甲", "jiǎ", "盔甲"}, {"旗", "qí", "红旗"}, {"鼓", "gǔ", "大鼓"},
	{"号", "hào", "号角"}, {"车", "chē", "矿车"}, {"轮", "lún", "车轮"}, {"轨", "guǐ", "轨道"},
	{"帆", "fān", "白帆"}, {"桨", "jiǎng", "船桨"}, {"岛", "dǎo", "海岛"}, {"岸", "àn", "对岸"},
	{"谷", "gǔ", "山谷"}, {"坡", "pō", "山坡"}, {"顶", "dǐng", "山顶"}, {"底", "dǐ", "海底"},
	{"崖", "yá", "悬崖"}, {"村", "cūn", "村庄"}, {"城", "chéng", "城堡"}, {"塔", "tǎ", "高塔"},
	{"井", "jǐng", "水井"}, {"池", "chí", "水池"}, {"园", "yuán", "花园"}, {"场", "chǎng", "广场"},
	{"市", "shì", "集市"}, {"信", "xìn", "信件"}, {"图", "tú", "地图"}, {"秘", "mì", "秘密"},
	{"密", "mì", "密林"}, {"谜", "mí", "谜题"}, {"题", "tí", "问题"}, {"法", "fǎ", "办法"},
	{"功", "gōng", "成功"}, {"胜", "shèng", "胜利"}, {"利", "lì", "顺利"}, {"希", "xī", "希望"},
	{"梦", "mèng", "梦想"}, {"世", "shì", "世界"}, {"界", "jiè", "世界"}, {"探", "tàn", "探险"},
}

func buildScaffoldCharSet(raw string) map[string]bool {
	set := make(map[string]bool)
	for _, r := range raw {
		if unicode.Is(unicode.Han, r) {
			set[string(r)] = true
		}
	}
	return set
}

// allocateTargetBudget enforces a strict total unfamiliar-character budget (e.g. 10),
// prioritizing review targets first, then observe targets, and only allocating new characters
// from remaining capacity (never exceeding totalBudget).
type childVocabStat struct {
	Character        string `json:"character"`
	Pinyin           string `json:"pinyin"`
	ExposureCount    int    `json:"exposure_count"`
	HelpedViewCount  int    `json:"helped_view_count"`
	HelpCount        int    `json:"help_count"`
	LastHelpAt       string `json:"last_help_at"`
	LastSeenAt       string `json:"last_seen_at"`
	PostHelpUnhelped int    `json:"post_help_unhelped"`
	EstimatedStatus  string `json:"estimated_status"`
}

func (s *Server) queryChildVocabularyStats(ctx context.Context, childID string) ([]childVocabStat, error) {
	return s.queryChildVocabularyStatsAt(ctx, childID, time.Now().UTC())
}

func (s *Server) queryChildVocabularyStatsAt(ctx context.Context, childID string, now time.Time) ([]childVocabStat, error) {
	rows, err := s.db.QueryContext(ctx, `
		WITH token_views AS (
			SELECT
				st.character,
				st.pinyin,
				sv.id AS view_id,
				sv.entered_at,
				COUNT(CASE WHEN ce.is_valid = 1 THEN ce.id END) AS view_help_count,
				MAX(CASE WHEN ce.is_valid = 1 THEN ce.clicked_at END) AS view_last_help_at
			FROM sentence_views sv
			JOIN reading_sessions rs ON sv.session_id = rs.id
			JOIN story_sentences ss ON sv.sentence_id = ss.id
			JOIN sentence_tokens st ON st.sentence_id = ss.id
			LEFT JOIN character_events ce ON ce.sentence_view_id = sv.id AND ce.token_id = st.id
			WHERE rs.child_id = ?
			  AND sv.is_valid = 1
			  AND rs.mode = 'solo'
			  AND rs.pinyin_hint_enabled = 0
			GROUP BY st.character, st.pinyin, sv.id, sv.entered_at
		),
		char_agg AS (
			SELECT
				character,
				pinyin,
				COUNT(*) AS exposure_count,
				SUM(CASE WHEN view_help_count > 0 THEN 1 ELSE 0 END) AS helped_view_count,
				SUM(view_help_count) AS help_count,
				MAX(view_last_help_at) AS last_help_at,
				MAX(entered_at) AS last_seen_at
			FROM token_views
			GROUP BY character, pinyin
		)
		SELECT
			ca.character,
			ca.pinyin,
			ca.exposure_count,
			ca.helped_view_count,
			ca.help_count,
			COALESCE(ca.last_help_at, ''),
			COALESCE(ca.last_seen_at, ''),
			(
				SELECT COUNT(*)
				FROM token_views tv
				WHERE tv.character = ca.character
				  AND tv.pinyin = ca.pinyin
				  AND tv.view_help_count = 0
				  AND (ca.last_help_at IS NULL OR julianday(tv.entered_at) > julianday(ca.last_help_at))
			) AS post_help_unhelped
		FROM char_agg ca
			ORDER BY ca.help_count DESC, ca.exposure_count DESC, ca.character, ca.pinyin
		`, childID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	stats := []childVocabStat{}
	for rows.Next() {
		var st childVocabStat
		if err := rows.Scan(
			&st.Character, &st.Pinyin, &st.ExposureCount, &st.HelpedViewCount,
			&st.HelpCount, &st.LastHelpAt, &st.LastSeenAt, &st.PostHelpUnhelped,
		); err != nil {
			continue
		}
		if !isSingleHanChar(st.Character) {
			continue
		}
		_, _, _, _, activeNeeds := computeForgettingMetrics(
			st.ExposureCount, st.HelpedViewCount, st.HelpCount, st.PostHelpUnhelped,
			st.LastHelpAt, st.LastSeenAt, now,
		)
		if activeNeeds {
			st.EstimatedStatus = "needs_support"
		} else if st.ExposureCount < 3 {
			st.EstimatedStatus = "insufficient_evidence"
		} else {
			st.EstimatedStatus = "likely_familiar"
		}
		stats = append(stats, st)
	}
	return stats, nil
}

func allocateTargetBudget(
	forgettingReview []planTarget,
	forgettingObserve []planTarget,
	totalBudget, maxReview, maxObserve, maxNew int,
) ([]planTarget, []planTarget, int) {
	if totalBudget < 0 {
		totalBudget = 0
	}
	if maxReview < 0 {
		maxReview = 0
	}
	if maxObserve < 0 {
		maxObserve = 0
	}
	if maxNew < 0 {
		maxNew = 0
	}
	remaining := totalBudget

	revLimit := maxReview
	if revLimit > remaining {
		revLimit = remaining
	}
	if revLimit > len(forgettingReview) {
		revLimit = len(forgettingReview)
	}
	if revLimit < 0 {
		revLimit = 0
	}
	reviewTargets := make([]planTarget, revLimit)
	copy(reviewTargets, forgettingReview[:revLimit])
	remaining -= revLimit

	obsLimit := maxObserve
	if obsLimit > remaining {
		obsLimit = remaining
	}
	if obsLimit > len(forgettingObserve) {
		obsLimit = len(forgettingObserve)
	}
	if obsLimit < 0 {
		obsLimit = 0
	}
	observeTargets := make([]planTarget, obsLimit)
	copy(observeTargets, forgettingObserve[:obsLimit])
	remaining -= obsLimit

	newQuota := remaining
	if newQuota > maxNew {
		newQuota = maxNew
	}
	if newQuota < 0 {
		newQuota = 0
	}
	return reviewTargets, observeTargets, newQuota
}

func (s *Server) loadChildStoryPlanInputs(ctx context.Context, childID string) (*childStoryPlanInputs, error) {
	now := time.Now().UTC()
	stats, err := s.queryChildVocabularyStatsAt(ctx, childID, now)
	if err != nil {
		return nil, err
	}

	unreadStoryChars := map[string]bool{}
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT st.character
		FROM stories s
		JOIN story_versions sv ON sv.story_id = s.id AND sv.status = 'published'
		JOIN story_sentences ss ON ss.version_id = sv.id
		JOIN sentence_tokens st ON st.sentence_id = ss.id
		WHERE s.status = 'published'
		  AND NOT EXISTS (
			SELECT 1 FROM reading_sessions rs
			WHERE rs.child_id = ?
			  AND rs.story_version_id = sv.id
			  AND rs.status = 'completed'
		  )
	`, childID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ch string
		if err := rows.Scan(&ch); err != nil {
			return nil, err
		}
		if isSingleHanChar(ch) {
			unreadStoryChars[ch] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &childStoryPlanInputs{Vocabulary: stats, UnreadStoryChars: unreadStoryChars, Now: now}, nil
}

func promptVocabularyFingerprints(stats []childVocabStat, now time.Time) []promptVocabularyFingerprint {
	type rankedTarget struct {
		fingerprint promptVocabularyFingerprint
		urgency     float64
	}
	var review, observe []rankedTarget
	var familiar []promptVocabularyFingerprint
	for _, st := range stats {
		if !isSingleHanChar(st.Character) {
			continue
		}
		retention, retPct, urgency, stage, activeNeedsSupport := computeForgettingMetrics(
			st.ExposureCount, st.HelpedViewCount, st.HelpCount, st.PostHelpUnhelped,
			st.LastHelpAt, st.LastSeenAt, now,
		)
		fp := promptVocabularyFingerprint{
			Character:        st.Character,
			Pinyin:           st.Pinyin,
			RetentionPct:     retPct,
			ForgettingStage:  stage,
			RecommendedWords: content.MatchWordsForCharPinyin(st.Character, st.Pinyin),
		}
		if activeNeedsSupport || (st.ExposureCount >= 3 && retention < storyPromptReviewThreshold) {
			fp.Category = "review"
			fp.TargetRepetitions = storyPromptReviewRepetitions
			review = append(review, rankedTarget{fingerprint: fp, urgency: urgency})
		} else if st.ExposureCount < 3 {
			fp.Category = "observe"
			fp.TargetRepetitions = storyPromptObserveRepetitions
			observe = append(observe, rankedTarget{fingerprint: fp, urgency: urgency})
		} else {
			fp.Category = "familiar"
			fp.TargetRepetitions = storyPromptFamiliarRepetitions
			familiar = append(familiar, fp)
		}
	}
	byPriority := func(targets []rankedTarget) {
		sort.SliceStable(targets, func(i, j int) bool {
			if targets[i].urgency == targets[j].urgency {
				if targets[i].fingerprint.Character == targets[j].fingerprint.Character {
					return targets[i].fingerprint.Pinyin < targets[j].fingerprint.Pinyin
				}
				return targets[i].fingerprint.Character < targets[j].fingerprint.Character
			}
			return targets[i].urgency > targets[j].urgency
		})
		for i := range targets {
			targets[i].fingerprint.Priority = i + 1
		}
	}
	byPriority(review)
	byPriority(observe)

	result := make([]promptVocabularyFingerprint, 0, len(review)+len(observe)+len(familiar))
	for _, t := range review {
		result = append(result, t.fingerprint)
	}
	for _, t := range observe {
		result = append(result, t.fingerprint)
	}
	result = append(result, familiar...)
	sort.Slice(result, func(i, j int) bool {
		if result[i].Character == result[j].Character {
			return result[i].Pinyin < result[j].Pinyin
		}
		return result[i].Character < result[j].Character
	})
	return result
}

func (s *Server) childStoryPromptInputState(childID string, inputs *childStoryPlanInputs) (string, string, error) {
	if inputs == nil {
		return "", "", errors.New("missing story plan inputs")
	}
	algorithmVersion := strings.TrimSpace(s.promptAlgorithmVersion)
	if algorithmVersion == "" {
		algorithmVersion = childStoryPromptAlgorithmVersion
	}
	templateVersion := strings.TrimSpace(s.promptTemplateVersion)
	if templateVersion == "" {
		templateVersion = childStoryPromptTemplateVersion
	}
	starterPoolJSON, err := json.Marshal(gradedStarterPool)
	if err != nil {
		return "", "", err
	}
	starterPoolHash := sha256.Sum256(starterPoolJSON)
	settings := promptGenerationSettings{
		ReadingDurationMinutes: 10,
		TargetCharsMin:         360,
		TargetCharsMax:         450,
		TargetSentencesMin:     16,
		TargetSentencesMax:     20,
		CharsPerSentenceMin:    18,
		CharsPerSentenceMax:    24,
		MasteredRatioMin:       90,
		MasteredRatioMax:       92,
		UnfamiliarRatioMin:     8,
		UnfamiliarRatioMax:     10,
		TotalTargetBudget:      storyPromptTotalBudget,
		MaxReviewTargets:       storyPromptMaxReview,
		MaxObserveTargets:      storyPromptMaxObserve,
		MaxNewCandidates:       storyPromptMaxNew,
		ReviewRepetitions:      storyPromptReviewRepetitions,
		ObserveRepetitions:     storyPromptObserveRepetitions,
		FamiliarRepetitions:    storyPromptFamiliarRepetitions,
		ReviewThresholdPct:     int(storyPromptReviewThreshold * 100),
		ScaffoldWords:          foundationalScaffoldWords,
		StarterPoolHash:        hex.EncodeToString(starterPoolHash[:]),
	}
	unreadChars := make([]string, 0, len(inputs.UnreadStoryChars))
	for ch := range inputs.UnreadStoryChars {
		unreadChars = append(unreadChars, ch)
	}
	sort.Strings(unreadChars)
	state := struct {
		ChildID               string                        `json:"child_id"`
		AlgorithmVersion      string                        `json:"algorithm_version"`
		TemplateVersion       string                        `json:"template_version"`
		Vocabulary            []childVocabStat              `json:"vocabulary"`
		PlannedVocabulary     []promptVocabularyFingerprint `json:"planned_vocabulary"`
		UnreadStoryCharacters []string                      `json:"unread_story_characters"`
		Settings              promptGenerationSettings      `json:"settings"`
	}{
		ChildID:               childID,
		AlgorithmVersion:      algorithmVersion,
		TemplateVersion:       templateVersion,
		Vocabulary:            inputs.Vocabulary,
		PlannedVocabulary:     promptVocabularyFingerprints(inputs.Vocabulary, inputs.Now),
		UnreadStoryCharacters: unreadChars,
		Settings:              settings,
	}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		return "", "", err
	}
	hash := sha256.Sum256(stateJSON)
	return hex.EncodeToString(hash[:]), string(stateJSON), nil
}

func (s *Server) buildChildStoryPlan(ctx context.Context, childID string) (*childStoryPlanResult, error) {
	inputs, err := s.loadChildStoryPlanInputs(ctx, childID)
	if err != nil {
		return nil, err
	}
	return s.buildChildStoryPlanFromInputs(ctx, childID, inputs)
}

func (s *Server) buildChildStoryPlanFromInputs(ctx context.Context, childID string, inputs *childStoryPlanInputs) (*childStoryPlanResult, error) {
	if inputs == nil {
		return nil, errors.New("missing story plan inputs")
	}
	stats := inputs.Vocabulary

	var forgettingReview []planTarget
	var forgettingObserve []planTarget
	familiarAnchors := []planTarget{}
	seenChars := map[string]bool{}
	now := inputs.Now
	totalTracked := 0

	for _, st := range stats {
		if !isSingleHanChar(st.Character) {
			continue
		}
		totalTracked++
		seenChars[st.Character] = true
		words := content.MatchWordsForCharPinyin(st.Character, st.Pinyin)
		ret, retPct, urgency, stage, activeNeedsSupport := computeForgettingMetrics(
			st.ExposureCount, st.HelpedViewCount, st.HelpCount, st.PostHelpUnhelped,
			st.LastHelpAt, st.LastSeenAt, now,
		)

		item := planTarget{
			Character:        st.Character,
			Pinyin:           st.Pinyin,
			HelpCount:        st.HelpCount,
			ExposureCount:    st.ExposureCount,
			RecommendedWords: words,
			RetentionPct:     retPct,
			ForgettingStage:  stage,
			Urgency:          urgency,
		}

		if activeNeedsSupport || (st.ExposureCount >= 3 && ret < 0.78) {
			item.TargetRepetitions = 3
			item.Reason = fmt.Sprintf("%s，需在 10 分钟故事不同章节自然复现 ≥3 次", stage)
			forgettingReview = append(forgettingReview, item)
		} else if st.ExposureCount < 3 {
			item.TargetRepetitions = 2
			item.Reason = fmt.Sprintf("%s，需在故事中补充复现 ≥2 次以跨过遗忘拐点", stage)
			forgettingObserve = append(forgettingObserve, item)
		} else {
			item.TargetRepetitions = 1
			item.Reason = fmt.Sprintf("%s，作为已掌握熟字全面复用", stage)
			familiarAnchors = append(familiarAnchors, item)
		}
	}

	sort.Slice(forgettingReview, func(i, j int) bool { return forgettingReview[i].Urgency > forgettingReview[j].Urgency })
	sort.Slice(forgettingObserve, func(i, j int) bool { return forgettingObserve[i].Urgency > forgettingObserve[j].Urgency })

	totalBudget := 10
	reviewTargets, observeTargets, newQuota := allocateTargetBudget(
		forgettingReview,
		forgettingObserve,
		totalBudget,
		7, // maxReview
		4, // maxObserve
		6, // maxNew
	)
	forgettingCount := len(reviewTargets) + len(observeTargets)

	type sessionMetric struct {
		SessionID                    string                   `json:"session_id"`
		Date                         string                   `json:"date"`
		StartedAt                    string                   `json:"started_at"`
		Minutes                      int                      `json:"minutes"`
		Title                        string                   `json:"title"`
		Status                       string                   `json:"status"`
		ValidSentenceCount           int                      `json:"valid_sentence_count"`
		CharacterTapCount            int                      `json:"character_tap_count"`
		CharacterTapTexts            []readingQueryTextMetric `json:"character_tap_texts"`
		InferredActualReading        bool                     `json:"inferred_actual_reading"`
		ParentConfirmedActualReading *bool                    `json:"parent_confirmed_actual_reading"`
	}
	cstLoc := time.FixedZone("CST", 8*3600)
	sevenDaysAgo := now.AddDate(0, 0, -7)
	weeklyReadCount := 0
	var weeklyDwellMs int64
	var allDwellMs int64
	weeklyFallbackMins := 0
	allFallbackMins := 0
	var recentSessionsRev []sessionMetric

	type rawSessRow struct {
		id         string
		title      string
		startedStr string
		endedStr   string
		status     string
		curIdx     int
		confirmed  sql.NullInt64
	}
	var rawSessions []rawSessRow

	sessRows, sessErr := s.db.QueryContext(ctx, `
		SELECT rs.id, COALESCE(s.title, ''), rs.started_at, COALESCE(rs.ended_at, ''), rs.status,
		       rs.current_sentence_index, c.is_actual_reading
		FROM reading_sessions rs
		LEFT JOIN story_versions sv ON rs.story_version_id = sv.id
		LEFT JOIN stories s ON sv.story_id = s.id
		LEFT JOIN reading_session_reading_confirmations c ON c.session_id = rs.id
		WHERE rs.child_id = ?
		ORDER BY rs.started_at DESC
		LIMIT 30
	`, childID)
	if sessErr == nil {
		for sessRows.Next() {
			var r rawSessRow
			if err := sessRows.Scan(&r.id, &r.title, &r.startedStr, &r.endedStr, &r.status, &r.curIdx, &r.confirmed); err != nil {
				continue
			}
			rawSessions = append(rawSessions, r)
		}
		_ = sessRows.Close()
	}

	for _, r := range rawSessions {
		startT, okStart := parseSQLiteTime(r.startedStr)
		if !okStart {
			continue
		}
		effMs, viewCount, effectiveSentenceCount := s.computeSessionReadingStats(ctx, r.id)
		characterTapCount := s.countSessionCharacterTaps(ctx, r.id)
		// The suggestion uses valid, timed sentence exposure only; character taps add context but are not required.
		inferredActualReading := effectiveSentenceCount > 0 && effMs > 0
		var parentConfirmedActualReading *bool
		if r.confirmed.Valid {
			confirmed := r.confirmed.Int64 == 1
			parentConfirmedActualReading = &confirmed
		}
		mins := 0
		countsAsActualReading := readingSessionCountsAsActual(inferredActualReading, r.confirmed.Valid, parentConfirmedActualReading != nil && *parentConfirmedActualReading)
		if countsAsActualReading {
			if viewCount > 0 {
				if effMs > 0 {
					allDwellMs += effMs
					if !startT.Before(sevenDaysAgo) {
						weeklyDwellMs += effMs
					}
					mins = int(math.Round(float64(effMs) / 60000.0))
					if mins < 1 {
						mins = 1
					}
				}
			} else {
				if endT, okEnd := parseSQLiteTime(r.endedStr); okEnd && endT.After(startT) {
					diffMins := int(math.Round(endT.Sub(startT).Minutes()))
					if diffMins >= 1 && diffMins <= 120 {
						mins = diffMins
					}
				}
				if mins <= 0 && r.curIdx > 0 {
					est := int(math.Round(float64(r.curIdx+1) * 0.6))
					if est < 1 {
						est = 1
					}
					mins = est
				}
				allFallbackMins += mins
				if !startT.Before(sevenDaysAgo) {
					weeklyFallbackMins += mins
				}
			}
			if !startT.Before(sevenDaysAgo) {
				weeklyReadCount++
			}
		}
		recentSessionsRev = append(recentSessionsRev, sessionMetric{
			SessionID:                    r.id,
			Date:                         startT.In(cstLoc).Format("01-02"),
			StartedAt:                    startT.In(cstLoc).Format(time.RFC3339),
			Minutes:                      mins,
			Title:                        r.title,
			Status:                       r.status,
			ValidSentenceCount:           effectiveSentenceCount,
			CharacterTapCount:            characterTapCount,
			CharacterTapTexts:            s.sessionCharacterTapTexts(ctx, r.id),
			InferredActualReading:        inferredActualReading,
			ParentConfirmedActualReading: parentConfirmedActualReading,
		})
	}

	historyRecords := make([]readingSessionHistoryRecord, 0, 21)
	currentReadingRecord := confirmedReadingRecordMetric{}
	todayStart := time.Date(now.In(cstLoc).Year(), now.In(cstLoc).Month(), now.In(cstLoc).Day(), 0, 0, 0, 0, cstLoc)
	tomorrowStart := todayStart.AddDate(0, 0, 1)
	historyWindowRecordCount := 0
	confirmedRows, confirmedErr := s.db.QueryContext(ctx, `
		SELECT rs.id, rs.started_at, c.is_actual_reading
		FROM reading_sessions rs
		LEFT JOIN reading_session_reading_confirmations c ON c.session_id = rs.id
		WHERE rs.child_id = ?
		ORDER BY rs.started_at DESC
	`, childID)
	if confirmedErr == nil {
		for confirmedRows.Next() {
			var sessionID, startedStr string
			var parentConfirmed sql.NullInt64
			if err := confirmedRows.Scan(&sessionID, &startedStr, &parentConfirmed); err != nil {
				continue
			}
			startedAt, ok := parseSQLiteTime(startedStr)
			if !ok {
				continue
			}
			if !startedAt.Before(todayStart) {
				if startedAt.Before(tomorrowStart) && parentConfirmed.Valid && parentConfirmed.Int64 == 1 {
					effectiveMs, _, _ := s.computeSessionReadingStats(ctx, sessionID)
					if effectiveMs > 0 {
						currentReadingRecord.effectiveReadingMs += effectiveMs
						currentReadingRecord.characterTapCount += s.countSessionCharacterTaps(ctx, sessionID)
					}
				}
				continue
			}
			if historyWindowRecordCount < 14 {
				historyWindowRecordCount++
			}
			historyRecord := readingSessionHistoryRecord{
				parentConfirmedActualReading: parentConfirmed.Valid && parentConfirmed.Int64 == 1,
			}
			if historyRecord.parentConfirmedActualReading {
				effectiveMs, _, _ := s.computeSessionReadingStats(ctx, sessionID)
				if effectiveMs > 0 {
					historyRecord.metric = confirmedReadingRecordMetric{
						effectiveReadingMs: effectiveMs,
						characterTapCount:  s.countSessionCharacterTaps(ctx, sessionID),
					}
				}
			}
			historyRecords = append(historyRecords, historyRecord)
			if historyWindowRecordCount >= 14 && len(selectReadingValidityBaseline(historyRecords)) >= 7 {
				break
			}
		}
		_ = confirmedRows.Close()
	}
	historicalReadingRecords := selectReadingValidityBaseline(historyRecords)

	readingSessions := make([]sessionMetric, 0, len(recentSessionsRev))
	for i := len(recentSessionsRev) - 1; i >= 0; i-- {
		readingSessions = append(readingSessions, recentSessionsRev[i])
	}
	weeklyMinutes := int(math.Round(float64(weeklyDwellMs)/60000.0)) + weeklyFallbackMins
	allMinutes := int(math.Round(float64(allDwellMs)/60000.0)) + allFallbackMins
	totalReadMinutes := weeklyMinutes
	if totalReadMinutes == 0 {
		totalReadMinutes = allMinutes
	}
	readingValidity := buildReadingValiditySummary(historicalReadingRecords, currentReadingRecord)

	scaffoldChars := buildScaffoldCharSet(foundationalScaffoldWords)

	// Reuse the unread-story set captured with vocabulary for a coherent prompt snapshot.
	unreadStoryChars := inputs.UnreadStoryChars

	newCandidates := []planTarget{}
	pickedNew := map[string]bool{}
	appendCandidate := func(ch, py, sampleWord string) {
		words := content.MatchWordsForCharPinyin(ch, py)
		hasSample := false
		for _, w := range words {
			if w == sampleWord {
				hasSample = true
				break
			}
		}
		if !hasSample {
			words = append([]string{sampleWord}, words...)
		}
		pickedNew[ch] = true
		newCandidates = append(newCandidates, planTarget{
			Character:         ch,
			Pinyin:            py,
			RecommendedWords:  words,
			TargetRepetitions: 3,
			Reason:            "按 10 分钟阅读科学比例（8%~10% 生字率）新引入的拓展生字，建议跨章节复现 ≥3 次",
		})
	}

	// 第一轮：优先从 320 字分级词库中挑选既未读过、非基础脚手架字、也未排入待读故事的新字
	for _, st := range gradedStarterPool {
		if len(newCandidates) >= newQuota {
			break
		}
		if !seenChars[st.Ch] && !scaffoldChars[st.Ch] && !unreadStoryChars[st.Ch] && !pickedNew[st.Ch] {
			appendCandidate(st.Ch, st.Py, st.Word)
		}
	}
	// 第二轮兜底：若 320 字均已读过或已在待读故事中，则仅排除已读字与基础脚手架字
	if len(newCandidates) < newQuota {
		for _, st := range gradedStarterPool {
			if len(newCandidates) >= newQuota {
				break
			}
			if !seenChars[st.Ch] && !scaffoldChars[st.Ch] && !pickedNew[st.Ch] {
				appendCandidate(st.Ch, st.Py, st.Word)
			}
		}
	}

	var prompt strings.Builder
	prompt.WriteString("请为正在学习中文阅读的儿童编写一篇【10分钟阅读量（约 360~450 字，共 4 个章节、16~20 句话）】的趣味分级绘本故事。\n\n")
	prompt.WriteString("【一、十分钟阅读科学字数与最近发展区（ZPD）配比】\n")
	prompt.WriteString("- 目标阅读时长：10 分钟（按小学一年级儿童点读与理解速度 36~45 字/分钟测算）。\n")
	prompt.WriteString("- 篇幅与句长：共 4 个章节、16~20 句话（每页 1 句话，每句 18~24 个汉字，总字数 360~450 字）。\n")
	prompt.WriteString("- 科学识字配比（90%~92% 已掌握熟字 + 8%~10% 目标生字）：\n")
	prompt.WriteString(fmt.Sprintf("  1) 已掌握字词基座（占全篇总字数的 90%%~92%%，约 330~410 字次）：完整复用下方列出的全部已掌握字词（共 %d 个历史已掌握字音 + 基础高频熟字基座）。\n", len(familiarAnchors)))
	prompt.WriteString(fmt.Sprintf("  2) 科学比例生字池（占全篇总字数的 8%%~10%%，约 30~40 字次）：由系统根据【艾宾浩斯遗忘曲线】算出的 %d 个待复习生字 + %d 个全新拓展生字组成，每个生字在文中不同章节自然复现 2~3 次。\n\n", forgettingCount, len(newCandidates)))

	prompt.WriteString("【二、孩子已掌握的全部字词库（占全篇 90%~92%，请全面复用作为故事主干，切勿超纲使用未学过的生僻字）】\n")
	if len(familiarAnchors) > 0 {
		var famParts []string
		for _, t := range familiarAnchors {
			famParts = append(famParts, fmt.Sprintf("%s(%s：%s)", t.Character, t.Pinyin, strings.Join(t.RecommendedWords, "/")))
		}
		prompt.WriteString(fmt.Sprintf("- 历史已掌握的全部字词（共 %d 项，完整列出）：%s\n", len(familiarAnchors), strings.Join(famParts, "、")))
	} else {
		prompt.WriteString("- 历史已掌握字词：当前为初始建档阶段，尚无完整历史熟字记录，请直接使用下方基础高频熟字基座。\n")
	}
	prompt.WriteString(fmt.Sprintf("- 基础高频熟字与语法脚手架：%s\n\n", foundationalScaffoldWords))

	prompt.WriteString("【三、十分钟阅读科学比例生字池（占全篇 8%~10%：艾宾浩斯遗忘曲线复习字 + 新拓展生字）】\n")
	if len(reviewTargets) > 0 {
		var parts []string
		for _, t := range reviewTargets {
			parts = append(parts, fmt.Sprintf("「%s(%s)」（推荐词组：%s；状态：%s；要求自然复现 ≥%d 次）", t.Character, t.Pinyin, strings.Join(t.RecommendedWords, "/"), t.ForgettingStage, t.TargetRepetitions))
		}
		prompt.WriteString("1. 遗忘曲线急需复习生字（高频求助/接近遗忘临界点）：" + strings.Join(parts, "、") + "\n")
	}
	if len(observeTargets) > 0 {
		var parts []string
		for _, t := range observeTargets {
			parts = append(parts, fmt.Sprintf("「%s(%s)」（推荐词组：%s；状态：%s；要求自然复现 ≥%d 次）", t.Character, t.Pinyin, strings.Join(t.RecommendedWords, "/"), t.ForgettingStage, t.TargetRepetitions))
		}
		prompt.WriteString("2. 遗忘曲线待巩固生字（短期记忆巩固节点）：" + strings.Join(parts, "、") + "\n")
	}
	if len(reviewTargets) == 0 && len(observeTargets) == 0 {
		prompt.WriteString("1. 遗忘曲线待复习生字：当前无处于遗忘临界点的历史生字。\n")
	}
	if len(newCandidates) > 0 {
		var parts []string
		for _, t := range newCandidates {
			wSample := t.RecommendedWords
			if len(wSample) > 2 {
				wSample = wSample[:2]
			}
			parts = append(parts, fmt.Sprintf("「%s(%s，推荐词组：%s)」（要求跨章节自然复现 ≥%d 次）", t.Character, t.Pinyin, strings.Join(wSample, "/"), t.TargetRepetitions))
		}
		prompt.WriteString(fmt.Sprintf("3. 按科学比例新引入的拓展生字（共 %d 个，占全篇约 4%%~5%% 字次）：%s\n", len(newCandidates), strings.Join(parts, "、")))
	}

	prompt.WriteString("\n【四、排版与多音字语境强约束】\n")
	prompt.WriteString("- 请直接输出故事正文，每行严格对应 1 句话（共 16~20 行，或精简模式至少 5~8 行），不要输出多余解释。\n")
	prompt.WriteString("- 多音字必须严格匹配上述指定读音的语境词组（例如要求复习 háng 时使用“一行/银行”，要求复习 xíng 时使用“行走/通行”）。\n")
	prompt.WriteString("- 遗忘曲线复习字与新拓展生字应分布在故事的起承转合不同段落中（首次出现有上下文线索、中段复现、结尾巩固），严禁生硬堆砌。")

	return &childStoryPlanResult{
		ChildID: childID,
		Summary: map[string]any{
			"total_tracked_char_pinyins":  totalTracked,
			"needs_support_count":         len(reviewTargets),
			"insufficient_evidence_count": len(observeTargets),
			"likely_familiar_count":       len(familiarAnchors),
			"forgetting_curve_total":      forgettingCount,
			"new_candidates_count":        len(newCandidates),
			"reading_duration_minutes":    10,
			"target_total_chars":          "360~450",
			"weekly_read_count":           weeklyReadCount,
			"total_read_minutes":          totalReadMinutes,
			"reading_sessions":            readingSessions,
			"reading_validity":            readingValidity,
		},
		ReadingScience: map[string]any{
			"reading_duration_minutes":      10,
			"target_total_chars_min":        360,
			"target_total_chars_max":        450,
			"target_sentences_min":          16,
			"target_sentences_max":          20,
			"target_chars_per_sentence":     "18~24",
			"mastered_ratio_pct":            "90%~92%",
			"unfamiliar_ratio_pct":          "8%~10%",
			"target_unfamiliar_char_budget": totalBudget,
		},
		AvailableThemes:       content.BuiltinThemes,
		ReviewTargets:         reviewTargets,
		ObserveTargets:        observeTargets,
		FamiliarAnchors:       familiarAnchors,
		NewCandidates:         newCandidates,
		StoryGenerationPrompt: prompt.String(),
	}, nil
}

func (s *Server) handleChildStoryPlan(w http.ResponseWriter, r *http.Request, childID string) {
	plan, err := s.buildChildStoryPlan(r.Context(), childID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func isAllowedAnimationExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".mp4", ".webm", ".gif", ".webp":
		return true
	default:
		return false
	}
}

func isRewardAnimationFile(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".tmp") {
		return false
	}
	return strings.HasPrefix(lower, "reward.") || strings.HasPrefix(lower, "reward_")
}

func newRewardAnimationFilename(ext string) string {
	return newID("reward") + strings.ToLower(ext)
}

func removeExistingRewardAnimations(storyDir string) {
	removeOtherRewardAnimations(storyDir, "")
}

func removeOtherRewardAnimations(storyDir, keepName string) {
	entries, err := os.ReadDir(storyDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if isRewardAnimationFile(name) && name != keepName {
			_ = os.Remove(filepath.Join(storyDir, name))
		}
	}
}

// handleAdminStoriesSubroutes 分发 /api/v1/admin/stories/:id 及 /api/v1/admin/stories/:id/animation
func (s *Server) handleAdminStoriesSubroutes(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/stories/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) == 2 && parts[1] == "animation" {
		s.handleAdminStoryAnimation(w, r, parts[0])
		return
	}
	s.handleAdminDeleteStory(w, r)
}

// POST/DELETE /api/v1/admin/stories/:id/animation — 1 对 1 专属奖励动画安全流式上传与删除
// 失败时序保证：
// - POST: 每次使用唯一文件名写入临时文件 -> 重命名落盘（不覆盖旧文件） -> 更新 DB -> DB 失败则回滚删新文件，DB 成功后再清理旧文件
// - DELETE: 先更新 DB 清空 animation_url -> DB 失败不删文件，DB 成功后再清理磁盘文件
func (s *Server) handleAdminStoryAnimation(w http.ResponseWriter, r *http.Request, storyID string) {
	if err := content.ValidateSafeIdentifier("story_id", storyID); err != nil {
		writeError(w, http.StatusBadRequest, "valid story_id required")
		return
	}

	var existingTitle string
	err := s.db.QueryRowContext(
		r.Context(),
		"SELECT title FROM stories WHERE id = ? AND status != 'deleted'",
		storyID,
	).Scan(&existingTitle)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "story not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	storyDir := filepath.Join(s.cfg.MediaDir(), "stories", storyID)

	switch r.Method {
	case http.MethodPost:
		// 运行时复查外接盘挂载标记与磁盘空间（fail-closed）
		if statusCode, storageErr := s.verifyStorageWritable(); storageErr != nil {
			writeError(w, statusCode, storageErr.Error())
			return
		}

		maxBytes := s.maxUploadBytes()
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)

		memLimit := int64(8 << 20)
		if maxBytes < memLimit {
			memLimit = maxBytes
		}
		if err := r.ParseMultipartForm(memLimit); err != nil {
			if isMaxBytesErr(err) {
				writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("animation exceeds maximum upload limit (%d MB)", s.cfg.UploadMaxMB))
				return
			}
			writeError(w, http.StatusBadRequest, fmt.Sprintf("parse multipart form: %v", err))
			return
		}
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}

		file, header, err := r.FormFile("animation")
		if err != nil {
			writeError(w, http.StatusBadRequest, "missing 'animation' file field")
			return
		}
		defer func() { _ = file.Close() }()

		ext := strings.ToLower(filepath.Ext(header.Filename))
		if !isAllowedAnimationExt(ext) {
			writeError(w, http.StatusBadRequest, "unsupported animation format (allowed: .mp4, .webm, .gif, .webp)")
			return
		}

		if err := os.MkdirAll(storyDir, 0o755); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		// 先写入同目录临时文件
		tmpFile, err := os.CreateTemp(storyDir, ".reward_upload_*.tmp")
		if err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("create temp animation file: %v", err))
			return
		}
		tmpPath := tmpFile.Name()
		cleanupTmp := true
		defer func() {
			if cleanupTmp {
				_ = os.Remove(tmpPath)
			}
		}()

		written, copyErr := io.Copy(tmpFile, io.LimitReader(file, maxBytes+1))
		if copyErr != nil {
			_ = tmpFile.Close()
			if isMaxBytesErr(copyErr) {
				writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("animation exceeds maximum upload limit (%d MB)", s.cfg.UploadMaxMB))
				return
			}
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("save animation: %v", copyErr))
			return
		}
		if written > maxBytes {
			_ = tmpFile.Close()
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("animation exceeds maximum upload limit (%d MB)", s.cfg.UploadMaxMB))
			return
		}
		if written == 0 {
			_ = tmpFile.Close()
			writeError(w, http.StatusBadRequest, "uploaded animation file is empty")
			return
		}
		if err := tmpFile.Sync(); err != nil {
			_ = tmpFile.Close()
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("sync animation file: %v", err))
			return
		}
		if err := tmpFile.Close(); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = os.Chmod(tmpPath, 0o644)

		// 落盘提交前再次复查外接盘挂载状态
		if statusCode, storageErr := s.verifyStorageWritable(); storageErr != nil {
			writeError(w, statusCode, storageErr.Error())
			return
		}

		// 使用唯一新文件名提交，即使与旧动画同扩展名也绝不覆盖旧文件
		targetName := newRewardAnimationFilename(ext)
		targetPath := filepath.Join(storyDir, targetName)
		if err := os.Rename(tmpPath, targetPath); err != nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("commit animation file: %v", err))
			return
		}
		cleanupTmp = false

		mediaURL := fmt.Sprintf("/media/stories/%s/%s", storyID, targetName)
		if _, err := s.db.ExecContext(r.Context(), "UPDATE stories SET animation_url = ? WHERE id = ?", mediaURL, storyID); err != nil {
			// DB 更新失败：立即回滚删除新文件，旧文件与旧数据库记录完好无损
			_ = os.Remove(targetPath)
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}

		// DB 更新成功后，再清理旧动画文件
		removeOtherRewardAnimations(storyDir, targetName)

		writeJSON(w, http.StatusOK, map[string]any{
			"story_id":      storyID,
			"title":         existingTitle,
			"animation_url": mediaURL,
		})

	case http.MethodDelete:
		// 删除仅需确认外接盘在位（允许磁盘空间不足时删除以释放空间）
		if statusCode, storageErr := s.verifyDiskMountedOnly(); storageErr != nil {
			writeError(w, statusCode, storageErr.Error())
			return
		}
		// 严格先写数据库，再删磁盘文件；若数据库更新失败则保留磁盘文件
		if _, err := s.db.ExecContext(r.Context(), "UPDATE stories SET animation_url = '' WHERE id = ?", storyID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		removeExistingRewardAnimations(storyDir)
		writeJSON(w, http.StatusOK, map[string]any{
			"story_id":          storyID,
			"deleted_animation": true,
		})

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleAdminDeleteStory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/stories/")
	if trimmed == r.URL.Path {
		trimmed = strings.TrimPrefix(r.URL.Path, "/api/v1/stories/")
	}
	storyID := strings.Trim(trimmed, "/")
	if err := content.ValidateSafeIdentifier("story_id", storyID); err != nil {
		writeError(w, http.StatusBadRequest, "valid story_id required")
		return
	}

	var title string
	err := s.db.QueryRowContext(r.Context(), "SELECT title FROM stories WHERE id = ? AND status != 'deleted'", storyID).Scan(&title)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "story not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var sessionCount int
	_ = s.db.QueryRowContext(r.Context(), `
		SELECT COUNT(*) FROM reading_sessions rs
		JOIN story_versions sv ON rs.story_version_id = sv.id
		WHERE sv.story_id = ?
	`, storyID).Scan(&sessionCount)

	hardDelete := r.URL.Query().Get("hard") == "1" || sessionCount == 0
	if hardDelete {
		if _, err := s.db.ExecContext(r.Context(), "DELETE FROM stories WHERE id = ?", storyID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		now := time.Now().UTC().Format(time.RFC3339)
		_, _ = s.db.ExecContext(r.Context(), "UPDATE stories SET status = 'deleted' WHERE id = ?", storyID)
		_, _ = s.db.ExecContext(r.Context(), "UPDATE story_versions SET status = 'deleted' WHERE story_id = ?", storyID)
		_, _ = s.db.ExecContext(r.Context(), `
			UPDATE reading_sessions
			SET status = 'abandoned', end_reason = 'story_deleted', ended_at = COALESCE(ended_at, ?)
			WHERE status = 'active' AND story_version_id IN (SELECT id FROM story_versions WHERE story_id = ?)
		`, now, storyID)
	}

	storyMediaPath := filepath.Join(s.cfg.MediaDir(), "stories", storyID)
	if !strings.Contains(storyID, "..") {
		_ = os.RemoveAll(storyMediaPath)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":                 storyID,
		"title":                   title,
		"preserved_vocab_history": !hardDelete,
	})
}

func (s *Server) handleAdminQuickStory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		StoryID      string                      `json:"story_id"`
		Title        string                      `json:"title"`
		Theme        string                      `json:"theme"`
		Description  string                      `json:"description"`
		RawText      string                      `json:"raw_text"`
		CustomImages []content.CustomImageUpload `json:"custom_images"`
		ImageAPIURL  string                      `json:"image_api_url"`
		ImageAPIKey  string                      `json:"image_api_key"`
		ImageModel   string                      `json:"image_model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	req.RawText = strings.TrimSpace(req.RawText)
	if req.Title == "" || req.RawText == "" {
		writeError(w, http.StatusBadRequest, "title and raw_text are required")
		return
	}
	req.StoryID = strings.TrimSpace(req.StoryID)
	if req.StoryID == "" {
		req.StoryID = newID("story")
	} else if err := content.ValidateSafeIdentifier("story_id", req.StoryID); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Theme == "" {
		req.Theme = "勇气与探索（森林过河）"
	}

	var maxVer int
	_ = s.db.QueryRowContext(r.Context(), "SELECT COALESCE(MAX(version_number), 0) FROM story_versions WHERE story_id = ?", req.StoryID).Scan(&maxVer)
	nextVer := maxVer + 1
	versionID := fmt.Sprintf("%s_v%d", req.StoryID, nextVer)

	rawSentences := content.SplitSentences(req.RawText)
	if len(rawSentences) == 0 {
		writeError(w, http.StatusBadRequest, "no valid sentences found in raw_text")
		return
	}

	var imageURLs []string
	if len(req.CustomImages) > 0 {
		var saveErr error
		imageURLs, saveErr = content.SaveUserPreparedImages(s.cfg.MediaDir(), req.StoryID, versionID, req.CustomImages, len(rawSentences))
		if saveErr != nil {
			writeError(w, http.StatusBadRequest, saveErr.Error())
			return
		}
	}
	needsFallback := len(imageURLs) == 0
	if !needsFallback {
		for _, u := range imageURLs {
			if strings.TrimSpace(u) == "" {
				needsFallback = true
				break
			}
		}
	}
	if needsFallback {
		fallbackURLs, _ := content.RenderStoryIllustrations(
			r.Context(), s.cfg.MediaDir(), req.StoryID, versionID, req.Theme, rawSentences,
			req.ImageAPIURL, req.ImageAPIKey, req.ImageModel,
		)
		if len(imageURLs) == 0 {
			imageURLs = fallbackURLs
		} else {
			for idx := range imageURLs {
				if strings.TrimSpace(imageURLs[idx]) == "" && idx < len(fallbackURLs) {
					imageURLs[idx] = fallbackURLs[idx]
				}
			}
		}
	}

	var sentences []content.SentenceManifest
	for idx, sText := range rawSentences {
		sentID := fmt.Sprintf("%s_s%02d", versionID, idx)
		imgURL := ""
		if idx < len(imageURLs) {
			imgURL = imageURLs[idx]
		}
		tokens := content.SegmentAndAnnotate(sentID, sText)
		sentences = append(sentences, content.SentenceManifest{
			ID:            sentID,
			SequenceIndex: idx,
			Text:          sText,
			ImageURL:      imgURL,
			Tokens:        tokens,
		})
	}

	coverURL := ""
	if len(imageURLs) > 0 {
		coverURL = imageURLs[0]
	}

	manifest := &content.StoryManifest{
		StoryID:       req.StoryID,
		Title:         req.Title,
		Theme:         req.Theme,
		Description:   req.Description,
		CoverURL:      coverURL,
		VersionID:     versionID,
		VersionNumber: nextVer,
		Status:        "published",
		Sentences:     sentences,
	}

	if err := s.importer.SaveManifest(r.Context(), manifest); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	go s.precacheStoryVersionAudio(manifest.VersionID)

	writeJSON(w, http.StatusOK, map[string]any{
		"imported_story_id":   manifest.StoryID,
		"imported_version_id": manifest.VersionID,
		"version_number":      manifest.VersionNumber,
		"sentence_count":      len(manifest.Sentences),
		"cover_url":           coverURL,
	})
}

func (s *Server) handleAdminAutoGenerateStory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ChildID     string `json:"child_id"`
		Theme       string `json:"theme"`
		AutoPublish bool   `json:"auto_publish"`
		LLMAPIURL   string `json:"llm_api_url"`
		LLMAPIKey   string `json:"llm_api_key"`
		LLMModel    string `json:"llm_model"`
		ImageAPIURL string `json:"image_api_url"`
		ImageAPIKey string `json:"image_api_key"`
		ImageModel  string `json:"image_model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}

	var reviewWords, observeWords, newWords []string
	var reviewChars []string
	var reviewTargetsVal, observeTargetsVal, newCandidatesVal []content.PlanValidationTarget
	var prompt string
	if plan, err := s.buildChildStoryPlan(r.Context(), req.ChildID); err == nil && plan != nil {
		prompt = plan.StoryGenerationPrompt
		for _, t := range plan.ReviewTargets {
			reviewChars = append(reviewChars, t.Character)
			reviewWords = append(reviewWords, t.RecommendedWords...)
			reviewTargetsVal = append(reviewTargetsVal, content.PlanValidationTarget{
				Character:         t.Character,
				TargetRepetitions: t.TargetRepetitions,
			})
		}
		for _, t := range plan.ObserveTargets {
			observeWords = append(observeWords, t.RecommendedWords...)
			observeTargetsVal = append(observeTargetsVal, content.PlanValidationTarget{
				Character:         t.Character,
				TargetRepetitions: t.TargetRepetitions,
			})
		}
		for _, t := range plan.NewCandidates {
			newWords = append(newWords, t.RecommendedWords...)
			newCandidatesVal = append(newCandidatesVal, content.PlanValidationTarget{
				Character:         t.Character,
				TargetRepetitions: t.TargetRepetitions,
			})
		}
	}
	if len(newWords) == 0 {
		newWords = []string{"春风", "河水"}
	}

	apiURL := req.LLMAPIURL
	if apiURL == "" {
		apiURL = s.cfg.LLM.APIURL
	}
	apiKey := req.LLMAPIKey
	if apiKey == "" {
		apiKey = s.cfg.LLM.APIKey
	}
	model := req.LLMModel
	if model == "" {
		model = s.cfg.LLM.Model
	}
	draft, err := content.GenerateAdaptiveStoryDraft(r.Context(), content.AutoStorySpec{
		Theme:          req.Theme,
		ReviewWords:    reviewWords,
		ObserveWords:   observeWords,
		NewWords:       newWords,
		ReviewTargets:  reviewTargetsVal,
		ObserveTargets: observeTargetsVal,
		NewCandidates:  newCandidatesVal,
		Prompt:         prompt,
		LLMAPIURL:      apiURL,
		LLMAPIKey:      apiKey,
		LLMModel:       model,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	resp := map[string]any{
		"title":         draft.Title,
		"theme":         draft.Theme,
		"description":   draft.Description,
		"raw_text":      draft.RawText,
		"sentences":     draft.Sentences,
		"image_prompts": draft.ImagePrompts,
		"generator":     draft.Generator,
		"review_words":  reviewWords,
		"review_chars":  reviewChars,
		"validation":    draft.Validation,
		"published":     false,
	}

	canAutoPublish := req.AutoPublish
	if canAutoPublish && (draft.Generator == "smart_template" || draft.Validation == nil || !draft.Validation.Passed) {
		canAutoPublish = false
		resp["auto_publish_blocked"] = true
		resp["auto_publish_reason"] = "草稿未通过完整度与目标字覆盖校验（或已降级为短模板），已保留为草稿，请审阅或重试后再发布"
	}

	if canAutoPublish {
		storyID := newID("story")
		versionID := fmt.Sprintf("%s_v1", storyID)
		imageURLs, _ := content.RenderStoryIllustrations(
			r.Context(), s.cfg.MediaDir(), storyID, versionID, draft.Theme, draft.Sentences,
			req.ImageAPIURL, req.ImageAPIKey, req.ImageModel,
		)

		var sentences []content.SentenceManifest
		for idx, sText := range draft.Sentences {
			sentID := fmt.Sprintf("%s_s%02d", versionID, idx)
			imgURL := ""
			if idx < len(imageURLs) {
				imgURL = imageURLs[idx]
			}
			sentences = append(sentences, content.SentenceManifest{
				ID:            sentID,
				SequenceIndex: idx,
				Text:          sText,
				ImageURL:      imgURL,
				Tokens:        content.SegmentAndAnnotate(sentID, sText),
			})
		}
		coverURL := ""
		if len(imageURLs) > 0 {
			coverURL = imageURLs[0]
		}
		manifest := &content.StoryManifest{
			StoryID:       storyID,
			Title:         draft.Title,
			Theme:         draft.Theme,
			Description:   draft.Description,
			CoverURL:      coverURL,
			VersionID:     versionID,
			VersionNumber: 1,
			Status:        "published",
			Sentences:     sentences,
		}
		if err := s.importer.SaveManifest(r.Context(), manifest); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		go s.precacheStoryVersionAudio(manifest.VersionID)
		resp["published"] = true
		resp["imported_story_id"] = storyID
		resp["imported_version_id"] = versionID
		resp["version_number"] = 1
		resp["sentence_count"] = len(sentences)
		resp["cover_url"] = coverURL
		resp["image_urls"] = imageURLs
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStories(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	childID := r.URL.Query().Get("child_id")

	rows, err := s.db.QueryContext(r.Context(), `
		SELECT s.id, s.title, COALESCE(s.theme, ''), COALESCE(s.description, ''),
		       COALESCE(
		           NULLIF((
		               SELECT ss_img.image_url
		               FROM story_sentences ss_img
		               WHERE ss_img.version_id = sv.id AND COALESCE(TRIM(ss_img.image_url), '') != ''
		               ORDER BY ss_img.sequence_index ASC
		               LIMIT 1
		           ), ''),
		           COALESCE(s.cover_url, '')
		       ) AS cover_url,
		       COALESCE(s.animation_url, ''), COALESCE(s.created_at, ''),
		       COALESCE((SELECT status FROM story_animation_downloads WHERE story_id = s.id), CASE WHEN COALESCE(s.animation_url, '') <> '' THEN 'succeeded' ELSE '' END),
		       COALESCE((SELECT last_error FROM story_animation_downloads WHERE story_id = s.id), ''),
		       sv.id AS version_id, sv.version_number,
		       (SELECT COUNT(*) FROM story_sentences ss WHERE ss.version_id = sv.id) AS sentence_count,
		       EXISTS (
		           SELECT 1
		           FROM reading_sessions rs
		           JOIN story_versions read_sv ON read_sv.id = rs.story_version_id
		           WHERE rs.child_id = ? AND read_sv.story_id = s.id AND rs.status = 'completed'
		       ) AS has_completed
		FROM stories s
		JOIN story_versions sv ON sv.story_id = s.id
		WHERE s.status = 'published' AND sv.status = 'published'
		  AND sv.version_number = (
		      SELECT MAX(sv2.version_number) FROM story_versions sv2
		      WHERE sv2.story_id = s.id AND sv2.status = 'published'
			  )
		ORDER BY s.created_at DESC
		`, childID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = rows.Close() }()

	type storyItem struct {
		ID                      string `json:"id"`
		Title                   string `json:"title"`
		Theme                   string `json:"theme"`
		Description             string `json:"description"`
		CoverURL                string `json:"cover_url"`
		AnimationURL            string `json:"animation_url,omitempty"`
		AnimationDownloadStatus string `json:"animation_download_status,omitempty"`
		AnimationDownloadError  string `json:"animation_download_error,omitempty"`
		CreatedAt               string `json:"created_at,omitempty"`
		LatestVersionID         string `json:"latest_version_id"`
		VersionNumber           int    `json:"version_number"`
		SentenceCount           int    `json:"sentence_count"`
		ActiveSessionID         string `json:"active_session_id,omitempty"`
		ResumeSentenceIdx       int    `json:"resume_sentence_index"`
		ReviewCharCount         int    `json:"review_char_count"`
		HasCompleted            bool   `json:"has_completed"`
		RecommendedReason       string `json:"recommended_reason,omitempty"`
	}

	list := []storyItem{}
	for rows.Next() {
		var st storyItem
		if err := rows.Scan(
			&st.ID, &st.Title, &st.Theme, &st.Description, &st.CoverURL,
			&st.AnimationURL, &st.CreatedAt, &st.AnimationDownloadStatus, &st.AnimationDownloadError,
			&st.LatestVersionID, &st.VersionNumber, &st.SentenceCount, &st.HasCompleted,
		); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if childID != "" {
			_ = s.db.QueryRowContext(r.Context(), `
				SELECT id, current_sentence_index FROM reading_sessions
				WHERE child_id = ? AND story_version_id = ? AND status = 'active'
				ORDER BY started_at DESC LIMIT 1
			`, childID, st.LatestVersionID).Scan(&st.ActiveSessionID, &st.ResumeSentenceIdx)

			reviewRows, reviewErr := s.db.QueryContext(r.Context(), `
				SELECT DISTINCT st.character
				FROM story_sentences ss
				JOIN sentence_tokens st ON st.sentence_id = ss.id
				JOIN vocabulary_view vv ON vv.character = st.character AND vv.pinyin = st.pinyin
				WHERE ss.version_id = ? AND vv.child_id = ? AND vv.estimated_status = 'needs_support'
			`, st.LatestVersionID, childID)
			if reviewErr == nil {
				for reviewRows.Next() {
					var character string
					if err := reviewRows.Scan(&character); err == nil && isSingleHanChar(character) {
						st.ReviewCharCount++
					}
				}
				_ = reviewRows.Close()
			}

			if st.ActiveSessionID != "" {
				st.RecommendedReason = fmt.Sprintf("继续上次阅读（第 %d 句）", st.ResumeSentenceIdx+1)
			} else if st.ReviewCharCount > 0 {
				st.RecommendedReason = fmt.Sprintf("包含 %d 个重点复习字音", st.ReviewCharCount)
			} else {
				st.RecommendedReason = "适合当前阅读阶段"
			}
		}
		list = append(list, st)
	}
	writeJSON(w, http.StatusOK, map[string]any{"stories": list})
}

func (s *Server) handleStoryVersionDetail(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/stories/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) == 1 && parts[0] != "" && r.Method == http.MethodDelete {
		s.requireGuardianPIN(s.handleAdminDeleteStory)(w, r)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if len(parts) != 3 || parts[1] != "versions" {
		writeError(w, http.StatusNotFound, "expected /api/v1/stories/:id/versions/:vid")
		return
	}
	storyID, versionID := parts[0], parts[2]

	var title, theme, desc, coverURL, animationURL, animationDownloadStatus, animationDownloadError string
	var versionNum int
	err := s.db.QueryRowContext(r.Context(), `
		SELECT s.title, COALESCE(s.theme, ''), COALESCE(s.description, ''), COALESCE(s.cover_url, ''),
		       COALESCE(s.animation_url, ''),
		       COALESCE((SELECT status FROM story_animation_downloads WHERE story_id = s.id), CASE WHEN COALESCE(s.animation_url, '') <> '' THEN 'succeeded' ELSE '' END),
		       COALESCE((SELECT last_error FROM story_animation_downloads WHERE story_id = s.id), ''),
		       sv.version_number
		FROM stories s
		JOIN story_versions sv ON sv.story_id = s.id
		WHERE s.id = ? AND sv.id = ?
	`, storyID, versionID).Scan(&title, &theme, &desc, &coverURL, &animationURL, &animationDownloadStatus, &animationDownloadError, &versionNum)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "story version not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	sentRows, err := s.db.QueryContext(r.Context(), `
		SELECT id, sequence_index, text, COALESCE(image_url, ''), COALESCE(audio_url, '')
		FROM story_sentences
		WHERE version_id = ?
		ORDER BY sequence_index ASC
	`, versionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer func() { _ = sentRows.Close() }()

	type tokenDTO struct {
		ID              string `json:"id"`
		TokenIndex      int    `json:"token_index"`
		Character       string `json:"character"`
		Pinyin          string `json:"pinyin"`
		Word            string `json:"word"`
		WordIndex       int    `json:"word_index"`
		AudioURL        string `json:"audio_url"`
		IsPolyphone     bool   `json:"is_polyphone"`
		ProofreadStatus string `json:"proofread_status"`
	}
	type sentenceDTO struct {
		ID            string     `json:"id"`
		SequenceIndex int        `json:"sequence_index"`
		Text          string     `json:"text"`
		ImageURL      string     `json:"image_url"`
		AudioURL      string     `json:"audio_url"`
		Tokens        []tokenDTO `json:"tokens"`
	}

	sentences := []sentenceDTO{}
	for sentRows.Next() {
		var sent sentenceDTO
		if err := sentRows.Scan(&sent.ID, &sent.SequenceIndex, &sent.Text, &sent.ImageURL, &sent.AudioURL); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		sentences = append(sentences, sent)
	}
	_ = sentRows.Close()

	for i := range sentences {
		tokRows, err := s.db.QueryContext(r.Context(), `
				SELECT id, token_index, character, pinyin, word, word_index, COALESCE(audio_url, ''), is_polyphone, COALESCE(proofread_status, 'verified')
				FROM sentence_tokens
			WHERE sentence_id = ?
			ORDER BY token_index ASC
		`, sentences[i].ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		tokens := []tokenDTO{}
		needsReannotate := false
		for tokRows.Next() {
			var t tokenDTO
			var poly int
			if err := tokRows.Scan(&t.ID, &t.TokenIndex, &t.Character, &t.Pinyin, &t.Word, &t.WordIndex, &t.AudioURL, &poly, &t.ProofreadStatus); err != nil {
				_ = tokRows.Close()
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			t.IsPolyphone = poly == 1
			if t.ProofreadStatus == "" {
				t.ProofreadStatus = "verified"
			}
			if !s.isRealMediaAudio(t.AudioURL) {
				t.AudioURL = ""
			}
			if !isPunctuationChar(t.Character) && (t.Pinyin == "" || t.Pinyin == t.Character) {
				needsReannotate = true
			}
			tokens = append(tokens, t)
		}
		_ = tokRows.Close()
		if !s.isRealMediaAudio(sentences[i].AudioURL) {
			sentences[i].AudioURL = ""
		}
		if needsReannotate {
			reTokens := content.SegmentAndAnnotate(sentences[i].ID, sentences[i].Text)
			for idx := range tokens {
				if idx < len(reTokens) && tokens[idx].Character == reTokens[idx].Character {
					tokens[idx].Pinyin = reTokens[idx].Pinyin
					tokens[idx].Word = reTokens[idx].Word
					tokens[idx].WordIndex = reTokens[idx].WordIndex
					tokens[idx].IsPolyphone = reTokens[idx].IsPolyphone
					tokens[idx].ProofreadStatus = reTokens[idx].ProofreadStatus
					polyInt := 0
					if tokens[idx].IsPolyphone {
						polyInt = 1
					}
					_, _ = s.db.ExecContext(r.Context(), `
						UPDATE sentence_tokens SET pinyin = ?, word = ?, word_index = ?, is_polyphone = ?, proofread_status = ? WHERE id = ?
					`, tokens[idx].Pinyin, tokens[idx].Word, tokens[idx].WordIndex, polyInt, tokens[idx].ProofreadStatus, tokens[idx].ID)
				}
			}
		}
		sentences[i].Tokens = tokens
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"story_id":                  storyID,
		"version_id":                versionID,
		"version_number":            versionNum,
		"title":                     title,
		"theme":                     theme,
		"description":               desc,
		"cover_url":                 coverURL,
		"animation_url":             animationURL,
		"animation_download_status": animationDownloadStatus,
		"animation_download_error":  animationDownloadError,
		"sentences":                 sentences,
	})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ChildID           string `json:"child_id"`
		StoryVersionID    string `json:"story_version_id"`
		Mode              string `json:"mode"`
		PinyinHintEnabled bool   `json:"pinyin_hint_enabled"`
		ForceNew          bool   `json:"force_new"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if req.ChildID == "" || req.StoryVersionID == "" {
		writeError(w, http.StatusBadRequest, "child_id and story_version_id are required")
		return
	}
	if req.Mode == "" {
		req.Mode = "solo"
	}

	if !req.ForceNew {
		var existingID, mode, startedAt string
		var curIdx int
		err := s.db.QueryRowContext(r.Context(), `
			SELECT id, mode, current_sentence_index, started_at
			FROM reading_sessions
			WHERE child_id = ? AND story_version_id = ? AND status = 'active'
			ORDER BY started_at DESC LIMIT 1
		`, req.ChildID, req.StoryVersionID).Scan(&existingID, &mode, &curIdx, &startedAt)
		if err == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"id":                     existingID,
				"child_id":               req.ChildID,
				"story_version_id":       req.StoryVersionID,
				"mode":                   mode,
				"status":                 "active",
				"current_sentence_index": curIdx,
				"resumed":                true,
				"started_at":             startedAt,
			})
			return
		}
	}

	sessionID := newID("sess")
	now := time.Now().UTC().Format(time.RFC3339)
	pinyinInt := 0
	if req.PinyinHintEnabled {
		pinyinInt = 1
	}
	_, err := s.db.ExecContext(r.Context(), `
		INSERT INTO reading_sessions (
			id, child_id, story_version_id, mode, status, current_sentence_index, pinyin_hint_enabled, started_at
		) VALUES (?, ?, ?, ?, 'active', 0, ?, ?)
	`, sessionID, req.ChildID, req.StoryVersionID, req.Mode, pinyinInt, now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":                     sessionID,
		"child_id":               req.ChildID,
		"story_version_id":       req.StoryVersionID,
		"mode":                   req.Mode,
		"status":                 "active",
		"current_sentence_index": 0,
		"resumed":                false,
		"started_at":             now,
	})
}

func (s *Server) handleSessionEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/sessions/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) != 2 || parts[1] != "events" || parts[0] == "" {
		writeError(w, http.StatusNotFound, "expected /api/v1/sessions/:id/events")
		return
	}
	sessionID := parts[0]

	var payload events.BatchPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	res, err := s.events.IngestBatch(r.Context(), sessionID, payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if payload.SessionStatus == "completed" {
		go s.syncSessionPromptToGist(sessionID, payload.SessionStatus, payload.EndReason)
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) loadGistPromptSyncState(ctx context.Context) (*gistPromptSyncState, error) {
	state := &gistPromptSyncState{}
	err := s.db.QueryRowContext(ctx, `
		SELECT input_hash, input_state_json, body_hash, prompt_body, version, synced_at
		FROM gist_prompt_sync_state
		WHERE state_key = ?
	`, gistPromptSyncStateKey).Scan(
		&state.InputHash, &state.InputStateJSON, &state.BodyHash,
		&state.PromptBody, &state.Version, &state.SyncedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return state, nil
}

func (s *Server) saveGistPromptSyncState(ctx context.Context, state gistPromptSyncState) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO gist_prompt_sync_state
			(state_key, input_hash, input_state_json, body_hash, prompt_body, version, synced_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(state_key) DO UPDATE SET
			input_hash = excluded.input_hash,
			input_state_json = excluded.input_state_json,
			body_hash = excluded.body_hash,
			prompt_body = excluded.prompt_body,
			version = excluded.version,
			synced_at = excluded.synced_at,
			updated_at = CURRENT_TIMESTAMP
	`, gistPromptSyncStateKey, state.InputHash, state.InputStateJSON, state.BodyHash,
		state.PromptBody, state.Version, state.SyncedAt)
	return err
}

func promptBodyHash(body string) string {
	hash := sha256.Sum256([]byte(body))
	return hex.EncodeToString(hash[:])
}

func (s *Server) pushChildPromptToGist(ctx context.Context, childID, triggerType string) (*childStoryPlanResult, gistSyncStatus, error) {
	// 串行化并发同步请求，避免旧请求后发先至覆盖新提示词快照
	s.gistSyncMu.Lock()
	defer s.gistSyncMu.Unlock()

	recordStatus := func(st gistSyncStatus) { s.lastGistSyncStatus = st }
	inputs, err := s.loadChildStoryPlanInputs(ctx, childID)
	if err != nil {
		st := gistSyncStatus{Trigger: triggerType, Success: false, Error: "load story plan inputs failed"}
		recordStatus(st)
		return nil, st, err
	}
	inputHash, inputStateJSON, err := s.childStoryPromptInputState(childID, inputs)
	if err != nil {
		st := gistSyncStatus{Trigger: triggerType, Success: false, Error: "fingerprint story plan inputs failed"}
		recordStatus(st)
		return nil, st, err
	}
	previous, err := s.loadGistPromptSyncState(ctx)
	if err != nil {
		st := gistSyncStatus{Trigger: triggerType, Success: false, Error: "load Gist sync state failed"}
		recordStatus(st)
		return nil, st, err
	}
	if previous != nil {
		if previous.Version > s.lastGistSyncVersion {
			s.lastGistSyncVersion = previous.Version
		}
		if previous.InputHash == inputHash && previous.PromptBody != "" && previous.BodyHash == promptBodyHash(previous.PromptBody) {
			plan := &childStoryPlanResult{ChildID: childID, StoryGenerationPrompt: previous.PromptBody}
			st := gistSyncStatus{
				Version: previous.Version, SyncedAt: previous.SyncedAt,
				Success: true, Unchanged: true, Trigger: triggerType,
			}
			recordStatus(st)
			return plan, st, nil
		}
	}

	buildPlan := s.buildChildStoryPlanFromInputs
	if s.buildPromptPlanForSync != nil {
		buildPlan = s.buildPromptPlanForSync
	}
	plan, err := buildPlan(ctx, childID, inputs)
	if err != nil || plan == nil || strings.TrimSpace(plan.StoryGenerationPrompt) == "" {
		if err == nil {
			err = errors.New("empty story generation prompt")
		}
		log.Printf("[gist-sync] skip: buildChildStoryPlan failed for child %s: %v", childID, err)
		st := gistSyncStatus{Trigger: triggerType, Success: false, Error: "build story plan failed"}
		recordStatus(st)
		return nil, st, err
	}
	st := s.syncGeneratedPromptToGist(ctx, childID, triggerType, inputHash, inputStateJSON, plan, previous)
	recordStatus(st)
	return plan, st, nil
}

// syncGeneratedPromptToGist only commits state after a successful PATCH, or when
// an already-synced identical body makes the Gist update a successful no-op.
func (s *Server) syncGeneratedPromptToGist(
	ctx context.Context,
	childID, triggerType, inputHash, inputStateJSON string,
	plan *childStoryPlanResult,
	previous *gistPromptSyncState,
) gistSyncStatus {
	body := plan.StoryGenerationPrompt
	bodyHash := promptBodyHash(body)
	if previous != nil && previous.PromptBody == body && previous.BodyHash == bodyHash {
		state := gistPromptSyncState{
			InputHash: inputHash, InputStateJSON: inputStateJSON,
			BodyHash: previous.BodyHash, PromptBody: previous.PromptBody,
			Version: previous.Version, SyncedAt: previous.SyncedAt,
		}
		if err := s.saveGistPromptSyncState(ctx, state); err != nil {
			return gistSyncStatus{Version: previous.Version, SyncedAt: previous.SyncedAt, Trigger: triggerType, Success: false, Error: "persist unchanged prompt state failed: " + err.Error()}
		}
		return gistSyncStatus{
			Version: previous.Version, SyncedAt: previous.SyncedAt,
			Success: true, Unchanged: true, Trigger: triggerType,
		}
	}

	githubToken := strings.TrimSpace(os.Getenv("GITHUB_GIST_TOKEN"))
	if githubToken == "" {
		return gistSyncStatus{
			Version: s.lastGistSyncVersion, Trigger: triggerType, Success: false,
			Error: "GITHUB_GIST_TOKEN 未配置",
		}
	}

	loc := time.FixedZone("CST", 8*3600)
	now := time.Now().In(loc)
	updatedAt := now.Format("2006-01-02 15:04:05")
	var versionNum int64
	_, _ = fmt.Sscanf(now.Format("20060102150405"), "%d", &versionNum)
	lastVersion := s.lastGistSyncVersion
	if previous != nil && previous.Version > lastVersion {
		lastVersion = previous.Version
	}
	if versionNum <= lastVersion {
		versionNum = lastVersion + 1
	}
	versionStr := fmt.Sprintf("%d", versionNum)

	// 仅写入脱敏后的短哈希标识，不向 Gist 暴露孩子真实姓名或原始 session_id。
	childHash := sha256.Sum256([]byte(childID))
	childRef := hex.EncodeToString(childHash[:4])
	metaHeader := fmt.Sprintf(
		"<!-- READING_SYNC_META\nversion: %s\nupdated_at: %s\nchild_ref: %s\ntrigger: %s\n-->\n\n",
		versionStr, updatedAt, childRef, triggerType,
	)
	fullContent := metaHeader + body
	reqBody := map[string]any{
		"description": fmt.Sprintf("自适应阅读 10 分钟科学配比 AI 提示词 (最新更新: %s [%s])", updatedAt, triggerType),
		"files": map[string]any{
			"next_prompt.md": map[string]string{"content": fullContent},
		},
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return gistSyncStatus{Version: versionNum, SyncedAt: updatedAt, Trigger: triggerType, Success: false, Error: err.Error()}
	}

	const gistID = "aa8591c33578eb903d881cd133ec8fc3"
	apiBase := strings.TrimRight(strings.TrimSpace(s.gistAPIBaseURL), "/")
	if apiBase == "" {
		apiBase = "https://api.github.com/gists/" + gistID
	}
	backoff := s.gistSyncBackoff
	if backoff <= 0 {
		backoff = time.Second
	}
	client := &http.Client{Timeout: 10 * time.Second}
	const maxAttempts = 3
	var lastErr string
	var lastHTTP int
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPatch, apiBase, strings.NewReader(string(bodyBytes)))
		if reqErr != nil {
			lastErr = reqErr.Error()
			break
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Authorization", "Bearer "+githubToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "reader-gist-sync/1.1")

		resp, doErr := client.Do(req)
		if doErr != nil {
			lastErr = doErr.Error()
			lastHTTP = 0
			log.Printf("[gist-sync] attempt %d/%d network error: %v", attempt, maxAttempts, doErr)
		} else {
			lastHTTP = resp.StatusCode
			snippetBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				state := gistPromptSyncState{
					InputHash: inputHash, InputStateJSON: inputStateJSON,
					BodyHash: bodyHash, PromptBody: body,
					Version: versionNum, SyncedAt: updatedAt,
				}
				if err := s.saveGistPromptSyncState(ctx, state); err != nil {
					return gistSyncStatus{
						Version: versionNum, SyncedAt: updatedAt, HTTPStatus: resp.StatusCode,
						Attempts: attempt, Trigger: triggerType, Success: false,
						Error: "Gist patched but sync state persistence failed: " + err.Error(),
					}
				}
				s.lastGistSyncVersion = versionNum
				return gistSyncStatus{
					Version: versionNum, SyncedAt: updatedAt, Success: true,
					HTTPStatus: resp.StatusCode, Attempts: attempt, Trigger: triggerType,
				}
			}
			lastErr = fmt.Sprintf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(snippetBytes)))
			log.Printf("[gist-sync] attempt %d/%d failed: %s", attempt, maxAttempts, lastErr)
			if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
				return gistSyncStatus{
					Version: versionNum, SyncedAt: updatedAt, HTTPStatus: lastHTTP,
					Attempts: attempt, Trigger: triggerType, Success: false, Error: lastErr,
				}
			}
		}
		if attempt < maxAttempts {
			wait := backoff * time.Duration(1<<(attempt-1))
			select {
			case <-ctx.Done():
				return gistSyncStatus{
					Version: versionNum, SyncedAt: updatedAt, HTTPStatus: lastHTTP,
					Attempts: attempt, Trigger: triggerType, Success: false, Error: ctx.Err().Error(),
				}
			case <-time.After(wait):
			}
		}
	}
	return gistSyncStatus{
		Version: versionNum, SyncedAt: updatedAt, HTTPStatus: lastHTTP,
		Attempts: maxAttempts, Trigger: triggerType, Success: false, Error: lastErr,
	}
}

func (s *Server) handleAdminGistPushPrompt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		ChildID string `json:"child_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	childID := strings.TrimSpace(req.ChildID)
	if childID == "" {
		writeError(w, http.StatusBadRequest, "child_id is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	plan, syncStatus, err := s.pushChildPromptToGist(ctx, childID, "manual_push")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"child_id":                childID,
		"plan":                    plan,
		"story_generation_prompt": plan.StoryGenerationPrompt,
		"gist_sync":               syncStatus,
	})
}

const minEffectiveReadingDurationForGistSync = 10 * time.Minute

func (s *Server) syncSessionPromptToGist(sessionID, sessionStatus, _ string) {
	if sessionStatus != "completed" {
		log.Printf("[gist-sync] skip: session %s is not completed", sessionID)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var childID string
	err := s.db.QueryRowContext(ctx, `
		SELECT rs.child_id
		FROM reading_sessions rs
		WHERE rs.id = ?
	`, sessionID).Scan(&childID)
	if err != nil || childID == "" {
		log.Printf("[gist-sync] skip: session %s child lookup failed: %v", sessionID, err)
		s.gistSyncMu.Lock()
		s.lastGistSyncStatus = gistSyncStatus{Success: false, Error: "session child lookup failed"}
		s.gistSyncMu.Unlock()
		return
	}

	totalEffectiveMs, _, _ := s.computeSessionReadingStats(ctx, sessionID)
	if time.Duration(totalEffectiveMs)*time.Millisecond <= minEffectiveReadingDurationForGistSync {
		log.Printf("[gist-sync] skip: session %s effective reading duration %s is not above %s", sessionID, time.Duration(totalEffectiveMs)*time.Millisecond, minEffectiveReadingDurationForGistSync)
		return
	}

	_, _, _ = s.pushChildPromptToGist(ctx, childID, "completed")
}

func (s *Server) StartDailyStorySyncWorker() {
	go func() {
		loc := time.FixedZone("CST", 8*3600)
		for {
			now := time.Now().In(loc)
			next := time.Date(now.Year(), now.Month(), now.Day(), 3, 0, 0, 0, loc)
			if !now.Before(next) {
				next = next.Add(24 * time.Hour)
			}
			time.Sleep(time.Until(next))
			s.fetchAndImportLatestStoryFromGist()
		}
	}()
}

func nextDailyPromptSyncAt(now time.Time) time.Time {
	loc := time.FixedZone("Asia/Taipei", 8*3600)
	now = now.In(loc)
	next := time.Date(now.Year(), now.Month(), now.Day(), 23, 50, 0, 0, loc)
	if !now.Before(next) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

func (s *Server) StartDailyPromptSyncWorker() {
	go func() {
		for {
			next := nextDailyPromptSyncAt(time.Now())
			time.Sleep(time.Until(next))
			s.syncDailyPromptIfUpdated()
		}
	}()
}

func (s *Server) dailyPromptSyncChildID(ctx context.Context) (string, error) {
	state, err := s.loadGistPromptSyncState(ctx)
	if err != nil {
		return "", err
	}
	if state != nil {
		var previousInput struct {
			ChildID string `json:"child_id"`
		}
		if json.Unmarshal([]byte(state.InputStateJSON), &previousInput) == nil && previousInput.ChildID != "" {
			var existingChildID string
			err := s.db.QueryRowContext(ctx, `SELECT id FROM children WHERE id = ?`, previousInput.ChildID).Scan(&existingChildID)
			if err == nil {
				return existingChildID, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
		}
	}

	var childID string
	err = s.db.QueryRowContext(ctx, `SELECT id FROM children WHERE id = ?`, defaultPromptSyncChildID).Scan(&childID)
	if err == nil {
		return childID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	err = s.db.QueryRowContext(ctx, `SELECT id FROM children ORDER BY created_at ASC, id ASC LIMIT 1`).Scan(&childID)
	return childID, err
}

func (s *Server) syncDailyPromptIfUpdated() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	childID, err := s.dailyPromptSyncChildID(ctx)
	if err != nil {
		log.Printf("[gist-sync] daily check skipped: child lookup failed: %v", err)
		return
	}
	_, status, err := s.pushChildPromptToGist(ctx, childID, "daily_check")
	if err != nil {
		log.Printf("[gist-sync] daily check failed: %v", err)
		return
	}
	if !status.Success {
		log.Printf("[gist-sync] daily check failed: %s", status.Error)
		return
	}
	if status.Unchanged {
		log.Printf("[gist-sync] daily check: no prompt update for child %s", childID)
		return
	}
	log.Printf("[gist-sync] daily check pushed prompt version %d", status.Version)
}

type gistRewardAnimation struct {
	URL       string `json:"url"`
	Title     string `json:"title"`
	MediaType string `json:"media_type"`
	Poster    string `json:"poster"`
}

type gistStoryPayload struct {
	Version         string               `json:"version"`
	StoryID         string               `json:"story_id"`
	Title           string               `json:"title"`
	Theme           string               `json:"theme"`
	Description     string               `json:"description"`
	RawText         string               `json:"raw_text"`
	Sentences       []string             `json:"sentences"`
	CoverURL        string               `json:"cover_url"`
	ImageURLs       []string             `json:"image_urls"`
	Images          []string             `json:"images"`
	AnimationURL    string               `json:"animation_url"`
	RewardAnimation *gistRewardAnimation `json:"reward_animation"`
}

func gistStoryAnimationURL(payload gistStoryPayload) string {
	if payload.RewardAnimation != nil && strings.TrimSpace(payload.RewardAnimation.URL) != "" {
		return strings.TrimSpace(payload.RewardAnimation.URL)
	}
	return strings.TrimSpace(payload.AnimationURL)
}

func isYouTubeStoryAnimationURL(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.User != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	videoID := ""
	switch host {
	case "youtu.be", "www.youtu.be":
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if len(parts) == 1 {
			videoID = parts[0]
		}
	case "youtube.com", "www.youtube.com", "m.youtube.com", "youtube-nocookie.com", "www.youtube-nocookie.com":
		if parsed.Path == "/watch" {
			videoID = parsed.Query().Get("v")
		} else {
			parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
			if len(parts) == 2 {
				switch parts[0] {
				case "embed", "shorts", "live", "v":
					videoID = parts[1]
				}
			}
		}
	default:
		return false
	}
	if len(videoID) != 11 {
		return false
	}
	for _, r := range videoID {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

type gistImportResult struct {
	Status                  string   `json:"status"`
	Version                 string   `json:"version"`
	ImportedStoryID         string   `json:"imported_story_id,omitempty"`
	ImportedVersionID       string   `json:"imported_version_id,omitempty"`
	VersionNumber           int      `json:"version_number,omitempty"`
	Title                   string   `json:"title"`
	Theme                   string   `json:"theme"`
	Description             string   `json:"description"`
	RawText                 string   `json:"raw_text"`
	Sentences               []string `json:"sentences"`
	SentenceCount           int      `json:"sentence_count"`
	ImageCount              int      `json:"image_count"`
	LinesPerImage           string   `json:"lines_per_image"`
	CoverURL                string   `json:"cover_url,omitempty"`
	AnimationURL            string   `json:"animation_url,omitempty"`
	AnimationDownloadStatus string   `json:"animation_download_status,omitempty"`
	AnimationDownloadError  string   `json:"animation_download_error,omitempty"`
	ImageURLs               []string `json:"image_urls,omitempty"`
	Source                  string   `json:"source"`
}

func extractMetaField(content, fieldName string) string {
	prefix := fieldName + ":"
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		}
	}
	return ""
}

func parseGistStoryContent(contentStr string) (gistStoryPayload, bool) {
	contentStr = strings.TrimSpace(contentStr)
	if contentStr == "" {
		return gistStoryPayload{}, false
	}
	metaVer := extractMetaField(contentStr, "version")

	jsonPart := contentStr
	if idx := strings.Index(jsonPart, "-->"); idx >= 0 {
		jsonPart = strings.TrimSpace(jsonPart[idx+3:])
	}
	if startIdx := strings.Index(jsonPart, "{"); startIdx >= 0 {
		if endIdx := strings.LastIndex(jsonPart, "}"); endIdx > startIdx {
			jsonPart = jsonPart[startIdx : endIdx+1]
		}
	}

	var p gistStoryPayload
	if err := json.Unmarshal([]byte(jsonPart), &p); err == nil {
		if p.Version == "" {
			p.Version = metaVer
		}
		if strings.TrimSpace(p.Title) != "" && (len(p.Sentences) > 0 || strings.TrimSpace(p.RawText) != "") {
			return p, true
		}
	}
	return gistStoryPayload{}, false
}

func isBlockedOrPrivateIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		if ip4[0] == 0 || ip4[0] == 127 || (ip4[0] == 169 && ip4[1] == 254) || ip4[0] >= 224 {
			return true
		}
		return false
	}
	if len(ip) == net.IPv6len && (ip[0]&0xfe) == 0xfc {
		return true
	}
	return false
}

func validatePublicRemoteImageURL(rawURL string, allowLoopback bool) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid image url: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if !allowLoopback {
		if scheme != "https" {
			return nil, fmt.Errorf("disallowed image url scheme %q (only https allowed)", parsed.Scheme)
		}
	} else if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("disallowed image url scheme %q", parsed.Scheme)
	}
	if parsed.User != nil {
		return nil, errors.New("credentials in image url are not allowed")
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return nil, errors.New("empty host in image url")
	}
	if !allowLoopback {
		if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".internal") {
			return nil, fmt.Errorf("disallowed local host %q", host)
		}
		if ip := net.ParseIP(host); ip != nil && isBlockedOrPrivateIP(ip) {
			return nil, fmt.Errorf("disallowed private or loopback IP %s", ip.String())
		}
	}
	return parsed, nil
}

func (s *Server) newSSRFProtectedImageClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", host)
			}
			for _, ipAddr := range ips {
				if !s.allowLoopbackImageFetch && isBlockedOrPrivateIP(ipAddr.IP) {
					return nil, fmt.Errorf("ssrf blocked: host %s resolved to non-public IP %s", host, ipAddr.IP.String())
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   45 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects when fetching remote media")
			}
			_, err := validatePublicRemoteImageURL(req.URL.String(), s.allowLoopbackImageFetch)
			return err
		},
	}
}

// downloadRemoteStoryAnimation 使用 SSRF 防护客户端流式下载远程动画到唯一新文件名（不覆盖旧文件）
// 由调用方在 DB 更新成功后再清理旧动画；DB 更新失败则回滚删除新文件。
func (s *Server) downloadRemoteStoryAnimation(ctx context.Context, imgClient *http.Client, storyID, rawAnimURL string) (mediaURL, targetName, targetPath string) {
	rawAnimURL = strings.TrimSpace(rawAnimURL)
	if rawAnimURL == "" {
		return "", "", ""
	}
	if _, err := s.verifyStorageWritable(); err != nil {
		return "", "", ""
	}
	parsedU, err := validatePublicRemoteImageURL(rawAnimURL, s.allowLoopbackImageFetch)
	if err != nil {
		return "", "", ""
	}
	ext := strings.ToLower(filepath.Ext(parsedU.Path))
	if !isAllowedAnimationExt(ext) {
		ext = ".mp4"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedU.String(), nil)
	if err != nil {
		return "", "", ""
	}
	req.Header.Set("Cache-Control", "no-cache, no-store, max-age=0")
	req.Header.Set("User-Agent", "reader-gist-sync/1.0")
	resp, err := imgClient.Do(req)
	if err != nil {
		return "", "", ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", "", ""
	}
	maxBytes := storyAnimationMaxRemoteBytes
	if resp.ContentLength > maxBytes {
		return "", "", ""
	}
	if resp.ContentLength > 0 {
		freeMB, hasMinimum, err := s.cfg.CheckFreeDiskMB()
		if err != nil || !hasMinimum {
			return "", "", ""
		}
		requiredMB := s.cfg.MinFreeDiskMB + (uint64(resp.ContentLength)+(1<<20)-1)/(1<<20)
		if freeMB < requiredMB {
			return "", "", ""
		}
	}

	storyDir := filepath.Join(s.cfg.MediaDir(), "stories", storyID)
	if err := os.MkdirAll(storyDir, 0o755); err != nil {
		return "", "", ""
	}

	tmpFile, err := os.CreateTemp(storyDir, ".reward_remote_*.tmp")
	if err != nil {
		return "", "", ""
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	written, copyErr := io.Copy(tmpFile, io.LimitReader(resp.Body, maxBytes+1))
	syncErr := tmpFile.Sync()
	closeErr := tmpFile.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil || written < 512 || written > maxBytes {
		return "", "", ""
	}
	_ = os.Chmod(tmpPath, 0o644)

	if _, err := s.verifyStorageWritable(); err != nil {
		return "", "", ""
	}

	targetName = newRewardAnimationFilename(ext)
	targetPath = filepath.Join(storyDir, targetName)
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return "", "", ""
	}
	cleanupTmp = false

	return fmt.Sprintf("/media/stories/%s/%s", storyID, targetName), targetName, targetPath
}

func (s *Server) importGistStoryAnimation(ctx context.Context, imgClient *http.Client, storyID, rawAnimURL string) (mediaURL, targetName, targetPath string) {
	if isYouTubeStoryAnimationURL(rawAnimURL) {
		return strings.TrimSpace(rawAnimURL), "", ""
	}
	return s.downloadRemoteStoryAnimation(ctx, imgClient, storyID, rawAnimURL)
}

func (s *Server) downloadGistCoverImage(ctx context.Context, imgClient *http.Client, rawCoverURL string) ([]byte, string, error) {
	const maxCoverBytes = 8 * 1024 * 1024
	rawCoverURL = strings.TrimSpace(rawCoverURL)
	if rawCoverURL == "" {
		return nil, "", nil
	}

	var imageBytes []byte
	if strings.HasPrefix(strings.ToLower(rawCoverURL), "data:") {
		commaIdx := strings.Index(rawCoverURL, ",")
		if commaIdx < 0 {
			return nil, "", errors.New("invalid Gist cover data URL")
		}
		header := strings.ToLower(rawCoverURL[:commaIdx])
		if !strings.HasPrefix(header, "data:image/") || !strings.Contains(header, ";base64") {
			return nil, "", errors.New("Gist cover data URL must contain a base64 image")
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rawCoverURL[commaIdx+1:]))
		if err != nil {
			return nil, "", fmt.Errorf("decode Gist cover data URL: %w", err)
		}
		imageBytes = decoded
	} else {
		parsedURL, err := validatePublicRemoteImageURL(rawCoverURL, s.allowLoopbackImageFetch)
		if err != nil {
			return nil, "", err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
		if err != nil {
			return nil, "", err
		}
		request.Header.Set("Cache-Control", "no-cache, no-store, max-age=0")
		request.Header.Set("User-Agent", "reader-gist-sync/1.0")
		response, err := imgClient.Do(request)
		if err != nil {
			return nil, "", fmt.Errorf("fetch Gist cover image: %w", err)
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != http.StatusOK {
			return nil, "", fmt.Errorf("fetch Gist cover image: unexpected HTTP status %d", response.StatusCode)
		}
		imageBytes, err = io.ReadAll(io.LimitReader(response.Body, maxCoverBytes+1))
		if err != nil {
			return nil, "", fmt.Errorf("read Gist cover image: %w", err)
		}
	}

	if len(imageBytes) == 0 || len(imageBytes) > maxCoverBytes {
		return nil, "", fmt.Errorf("Gist cover image size must be between 1 byte and %d bytes", maxCoverBytes)
	}
	extensionByMIME := map[string]string{
		"image/jpeg": ".jpg",
		"image/png":  ".png",
		"image/webp": ".webp",
		"image/gif":  ".gif",
	}
	imageMIME := strings.ToLower(strings.Split(http.DetectContentType(imageBytes), ";")[0])
	ext, ok := extensionByMIME[imageMIME]
	if !ok {
		return nil, "", fmt.Errorf("unsupported Gist cover image type %q", imageMIME)
	}
	return imageBytes, ext, nil
}

func (s *Server) pullAndImportStoryFromGist(ctx context.Context, forceImport bool) (*gistImportResult, error) {
	// 入口处先校验外接盘挂载标记与磁盘空间（覆盖手动拉取与凌晨 3 点定时任务），防止外接盘缺失时写入路由器闪存
	if statusCode, storageErr := s.verifyStorageWritable(); storageErr != nil {
		return nil, &httpStatusError{statusCode: statusCode, err: storageErr}
	}

	const gistID = "aa8591c33578eb903d881cd133ec8fc3"
	githubToken := strings.TrimSpace(os.Getenv("GITHUB_GIST_TOKEN"))

	apiBase := strings.TrimRight(strings.TrimSpace(s.gistAPIBaseURL), "/")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	rawBase := strings.TrimRight(strings.TrimSpace(s.gistRawBaseURL), "/")
	if rawBase == "" {
		rawBase = "https://gist.githubusercontent.com/houalibaba/" + gistID + "/raw"
	}

	client := &http.Client{Timeout: 30 * time.Second}
	var payload gistStoryPayload
	var parsedOK bool
	var sourceUsed string
	var gistSiblingFiles map[string]struct {
		Content string `json:"content"`
		RawURL  string `json:"raw_url"`
	}

	apiURL := fmt.Sprintf("%s/gists/%s?t=%d", apiBase, gistID, time.Now().UnixNano())
	if apiReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil); err == nil {
		apiReq.Header.Set("Accept", "application/vnd.github+json")
		apiReq.Header.Set("Cache-Control", "no-cache, no-store, max-age=0")
		apiReq.Header.Set("Pragma", "no-cache")
		apiReq.Header.Set("User-Agent", "reader-gist-sync/1.0")
		if githubToken != "" {
			apiReq.Header.Set("Authorization", "Bearer "+githubToken)
		}
		if resp, err := client.Do(apiReq); err == nil {
			bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
			_ = resp.Body.Close()
			if readErr == nil && resp.StatusCode == http.StatusOK && len(bodyBytes) > 0 {
				var gistObj struct {
					Files map[string]struct {
						Content string `json:"content"`
						RawURL  string `json:"raw_url"`
					} `json:"files"`
				}
				if err := json.Unmarshal(bodyBytes, &gistObj); err == nil && len(gistObj.Files) > 0 {
					gistSiblingFiles = gistObj.Files
					candidateNames := []string{"next_story.json"}
					for fname := range gistObj.Files {
						if fname != "next_story.json" && strings.HasSuffix(strings.ToLower(fname), ".json") {
							candidateNames = append(candidateNames, fname)
						}
					}
					candidateNames = append(candidateNames, "next_prompt.md")
					for _, fname := range candidateNames {
						if f, ok := gistObj.Files[fname]; ok && strings.TrimSpace(f.Content) != "" {
							if p, ok := parseGistStoryContent(f.Content); ok {
								payload = p
								parsedOK = true
								sourceUsed = "github_api:" + fname
								break
							}
						}
					}
				}
			}
		}
	}

	if !parsedOK {
		candidates := []string{
			rawBase + "/next_story.json",
			rawBase + "/next_prompt.md",
		}
		for _, rawURL := range candidates {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s?t=%d", rawURL, time.Now().UnixNano()), nil)
			if err != nil {
				continue
			}
			req.Header.Set("Cache-Control", "no-cache, no-store, max-age=0")
			req.Header.Set("Pragma", "no-cache")
			req.Header.Set("User-Agent", "reader-gist-sync/1.0")
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
			_ = resp.Body.Close()
			if readErr != nil || resp.StatusCode != http.StatusOK || len(bodyBytes) == 0 {
				continue
			}
			if p, ok := parseGistStoryContent(string(bodyBytes)); ok {
				payload = p
				parsedOK = true
				sourceUsed = "raw_nocache:" + filepath.Base(rawURL)
				break
			}
		}
	}

	if !parsedOK {
		return nil, errors.New("Gist 中暂未找到有效的新故事 JSON（请确认 Gist 中已上传包含 title 与 sentences/raw_text 的 next_story.json）")
	}

	storyID := strings.TrimSpace(payload.StoryID)
	if storyID == "" {
		storyID = newID("story")
	} else if err := content.ValidateSafeIdentifier("story_id", storyID); err != nil {
		return nil, fmt.Errorf("invalid story_id in gist payload: %w", err)
	}

	rawSentences := payload.Sentences
	if len(rawSentences) == 0 {
		rawSentences = content.SplitSentences(payload.RawText)
	}
	if len(rawSentences) == 0 {
		return nil, errors.New("Gist 故事内容中没有解析到有效句子")
	}

	verStr := strings.TrimSpace(payload.Version)
	if verStr == "" {
		verStr = time.Now().In(time.FixedZone("CST", 8*3600)).Format("20060102150405")
	}
	versionTag := "[GistVersion:" + verStr + "]"

	if !forceImport {
		var existingID, existingTitle, existingVersionID, existingAnimURL, existingCoverURL string
		err := s.db.QueryRowContext(ctx, `
			SELECT s.id, s.title, COALESCE(s.animation_url, ''), COALESCE(s.cover_url, ''), COALESCE(
				(SELECT sv.id FROM story_versions sv WHERE sv.story_id = s.id AND sv.status = 'published' ORDER BY sv.version_number DESC LIMIT 1),
				''
			)
				FROM stories s
				WHERE s.description LIKE ? AND s.status != 'deleted'
				LIMIT 1
			`, "%"+versionTag+"%").Scan(&existingID, &existingTitle, &existingAnimURL, &existingCoverURL, &existingVersionID)
		if err == nil && existingID != "" {
			var existingImageURLs []string
			if existingVersionID != "" {
				rows, qErr := s.db.QueryContext(ctx, "SELECT COALESCE(image_url, '') FROM story_sentences WHERE version_id = ? ORDER BY sequence_index ASC", existingVersionID)
				if qErr == nil {
					for rows.Next() {
						var iu string
						if rows.Scan(&iu) == nil {
							existingImageURLs = append(existingImageURLs, iu)
						}
					}
					_ = rows.Close()
				}
			}
			if rawCoverURL := strings.TrimSpace(payload.CoverURL); rawCoverURL != "" {
				if existingVersionID == "" {
					return nil, errors.New("cannot save Gist cover for a story without a published version")
				}
				coverBytes, coverExt, coverErr := s.downloadGistCoverImage(ctx, s.newSSRFProtectedImageClient(), rawCoverURL)
				if coverErr != nil {
					return nil, fmt.Errorf("download Gist story cover: %w", coverErr)
				}
				if statusCode, storageErr := s.verifyStorageWritable(); storageErr != nil {
					return nil, &httpStatusError{statusCode: statusCode, err: storageErr}
				}
				localCoverURL, saveErr := content.SaveStoryCoverImage(s.cfg.MediaDir(), existingID, existingVersionID, coverExt, coverBytes)
				if saveErr != nil {
					return nil, saveErr
				}
				if _, dbErr := s.db.ExecContext(ctx, "UPDATE stories SET cover_url = ? WHERE id = ?", localCoverURL, existingID); dbErr != nil {
					return nil, fmt.Errorf("update existing Gist story cover: %w", dbErr)
				}
				existingCoverURL = localCoverURL
			}
			remoteAnimURL := gistStoryAnimationURL(payload)
			animationDownloadStatus, animationDownloadError := "", ""
			if remoteAnimURL != "" && isYouTubeStoryAnimationURL(remoteAnimURL) && remoteAnimURL != existingAnimURL {
				mediaURL, targetName, targetPath := s.importGistStoryAnimation(ctx, s.newSSRFProtectedImageClient(), existingID, remoteAnimURL)
				if mediaURL != "" {
					if _, dbErr := s.db.ExecContext(ctx, "UPDATE stories SET animation_url = ? WHERE id = ?", mediaURL, existingID); dbErr != nil {
						if targetPath != "" {
							_ = os.Remove(targetPath)
						}
					} else {
						existingAnimURL = mediaURL
						if targetName != "" {
							removeOtherRewardAnimations(filepath.Join(s.cfg.MediaDir(), "stories", existingID), targetName)
						}
					}
				}
			}
			if remoteAnimURL != "" && !isYouTubeStoryAnimationURL(remoteAnimURL) {
				animationDownloadStatus, err = s.enqueueStoryAnimationDownload(ctx, existingID, remoteAnimURL)
				if err != nil {
					animationDownloadStatus = "failed"
					animationDownloadError = err.Error()
				}
			}
			if animationDownloadStatus == "" && existingAnimURL != "" {
				animationDownloadStatus = "succeeded"
			}
			return &gistImportResult{
				Status:                  "already_imported",
				Version:                 verStr,
				ImportedStoryID:         existingID,
				ImportedVersionID:       existingVersionID,
				Title:                   existingTitle,
				Theme:                   payload.Theme,
				Description:             payload.Description,
				CoverURL:                existingCoverURL,
				RawText:                 strings.Join(rawSentences, "\n"),
				Sentences:               rawSentences,
				SentenceCount:           len(rawSentences),
				AnimationURL:            existingAnimURL,
				AnimationDownloadStatus: animationDownloadStatus,
				AnimationDownloadError:  animationDownloadError,
				ImageURLs:               existingImageURLs,
				Source:                  sourceUsed,
			}, nil
		}
	}

	imgLinks := payload.ImageURLs
	if len(imgLinks) == 0 {
		imgLinks = payload.Images
	}

	theme := strings.TrimSpace(payload.Theme)
	if theme == "" {
		theme = "我的世界·故事模式"
	}

	var maxVer int
	_ = s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version_number), 0) FROM story_versions WHERE story_id = ?", storyID).Scan(&maxVer)
	nextVer := maxVer + 1
	versionID := fmt.Sprintf("%s_v%d", storyID, nextVer)

	imgClient := s.newSSRFProtectedImageClient()
	var independentCoverBytes []byte
	var independentCoverExt string
	if rawCoverURL := strings.TrimSpace(payload.CoverURL); rawCoverURL != "" {
		var coverErr error
		independentCoverBytes, independentCoverExt, coverErr = s.downloadGistCoverImage(ctx, imgClient, rawCoverURL)
		if coverErr != nil {
			return nil, fmt.Errorf("download Gist story cover: %w", coverErr)
		}
	}
	var customImages []content.CustomImageUpload
	for idx, rawImg := range imgLinks {
		u := strings.TrimSpace(rawImg)
		if u == "" {
			continue
		}
		fname := fmt.Sprintf("chapter_%02d.webp", idx)
		var b64Data string

		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "data:") && gistSiblingFiles != nil {
			if sib, exists := gistSiblingFiles[u]; exists {
				if strings.TrimSpace(sib.RawURL) != "" {
					u = strings.TrimSpace(sib.RawURL)
				} else if strings.TrimSpace(sib.Content) != "" {
					u = strings.TrimSpace(sib.Content)
				}
			}
		}

		if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			parsedU, err := validatePublicRemoteImageURL(u, s.allowLoopbackImageFetch)
			if err != nil {
				continue
			}
			if ext := strings.ToLower(filepath.Ext(parsedU.Path)); ext != "" {
				fname = fmt.Sprintf("chapter_%02d%s", idx, ext)
			}
			imgReq, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedU.String(), nil)
			if err != nil {
				continue
			}
			imgReq.Header.Set("Cache-Control", "no-cache, no-store, max-age=0")
			imgReq.Header.Set("User-Agent", "reader-gist-sync/1.0")
			imgResp, err := imgClient.Do(imgReq)
			if err != nil {
				continue
			}
			imgBytes, readErr := io.ReadAll(io.LimitReader(imgResp.Body, 8*1024*1024))
			_ = imgResp.Body.Close()
			if readErr != nil || imgResp.StatusCode != http.StatusOK || len(imgBytes) == 0 {
				continue
			}
			b64Data = base64.StdEncoding.EncodeToString(imgBytes)
		} else if strings.HasPrefix(u, "data:") {
			if commaIdx := strings.Index(u, ","); commaIdx >= 0 {
				b64Data = strings.TrimSpace(u[commaIdx+1:])
			}
		} else {
			b64Data = u
		}

		if b64Data != "" {
			customImages = append(customImages, content.CustomImageUpload{
				Filename:   fname,
				DataBase64: b64Data,
			})
		}
	}

	// 写入图片和故事数据前再次复查外接盘挂载标记与磁盘空间（防下载期间掉盘误写闪存）
	if statusCode, storageErr := s.verifyStorageWritable(); storageErr != nil {
		return nil, &httpStatusError{statusCode: statusCode, err: storageErr}
	}

	var independentCoverURL string
	if len(independentCoverBytes) > 0 {
		var saveErr error
		independentCoverURL, saveErr = content.SaveStoryCoverImage(s.cfg.MediaDir(), storyID, versionID, independentCoverExt, independentCoverBytes)
		if saveErr != nil {
			return nil, saveErr
		}
	}

	var imageURLs []string
	if len(customImages) > 0 {
		var saveErr error
		imageURLs, saveErr = content.SaveUserPreparedImages(s.cfg.MediaDir(), storyID, versionID, customImages, len(rawSentences))
		if saveErr != nil {
			return nil, saveErr
		}
	}
	if len(imageURLs) == 0 {
		imageURLs, _ = content.RenderStoryIllustrations(
			ctx, s.cfg.MediaDir(), storyID, versionID, theme, rawSentences,
			"", "", "",
		)
	}

	var sentences []content.SentenceManifest
	for idx, sText := range rawSentences {
		sentID := fmt.Sprintf("%s_s%02d", versionID, idx)
		imgURL := ""
		if idx < len(imageURLs) {
			imgURL = imageURLs[idx]
		}
		sentences = append(sentences, content.SentenceManifest{
			ID:            sentID,
			SequenceIndex: idx,
			Text:          sText,
			ImageURL:      imgURL,
			Tokens:        content.SegmentAndAnnotate(sentID, sText),
		})
	}

	coverURL := independentCoverURL
	if coverURL == "" && len(imageURLs) > 0 {
		coverURL = imageURLs[0]
	}

	desc := strings.TrimSpace(payload.Description)
	if desc == "" {
		desc = fmt.Sprintf("主题【%s】· Gist 同步故事 %s", theme, versionTag)
	} else if !strings.Contains(desc, versionTag) {
		desc = desc + " " + versionTag
	}

	manifest := &content.StoryManifest{
		StoryID:       storyID,
		Title:         strings.TrimSpace(payload.Title),
		Theme:         theme,
		Description:   desc,
		CoverURL:      coverURL,
		VersionID:     versionID,
		VersionNumber: nextVer,
		Status:        "published",
		Sentences:     sentences,
	}

	if statusCode, storageErr := s.verifyStorageWritable(); storageErr != nil {
		return nil, &httpStatusError{statusCode: statusCode, err: storageErr}
	}
	if err := s.importer.SaveManifest(ctx, manifest); err != nil {
		return nil, err
	}

	remoteAnimURL := gistStoryAnimationURL(payload)
	localAnimURL := ""
	animationDownloadStatus, animationDownloadError := "", ""
	if remoteAnimURL != "" {
		if isYouTubeStoryAnimationURL(remoteAnimURL) {
			mediaURL, targetName, targetPath := s.importGistStoryAnimation(ctx, imgClient, manifest.StoryID, remoteAnimURL)
			if mediaURL != "" {
				if _, dbErr := s.db.ExecContext(ctx, "UPDATE stories SET animation_url = ? WHERE id = ?", mediaURL, manifest.StoryID); dbErr != nil {
					if targetPath != "" {
						_ = os.Remove(targetPath)
					}
				} else {
					localAnimURL = mediaURL
					if targetName != "" {
						removeOtherRewardAnimations(filepath.Join(s.cfg.MediaDir(), "stories", manifest.StoryID), targetName)
					}
				}
			}
		} else {
			var queueErr error
			animationDownloadStatus, queueErr = s.enqueueStoryAnimationDownload(ctx, manifest.StoryID, remoteAnimURL)
			if queueErr != nil {
				animationDownloadStatus = "failed"
				animationDownloadError = queueErr.Error()
			}
		}
	}
	if localAnimURL != "" {
		animationDownloadStatus = "succeeded"
	}

	go s.precacheStoryVersionAudio(manifest.VersionID)

	imgCount := len(customImages)
	if imgCount == 0 {
		imgCount = len(imageURLs)
	}
	linesRatio := fmt.Sprintf("共 %d 行", len(rawSentences))
	if imgCount > 0 {
		avgLines := float64(len(rawSentences)) / float64(imgCount)
		linesRatio = fmt.Sprintf("%d 张图平均分配 %d 行（每张图约 %.1f 行）", imgCount, len(rawSentences), avgLines)
	}

	return &gistImportResult{
		Status:                  "imported",
		Version:                 verStr,
		ImportedStoryID:         manifest.StoryID,
		ImportedVersionID:       manifest.VersionID,
		VersionNumber:           manifest.VersionNumber,
		Title:                   manifest.Title,
		Theme:                   manifest.Theme,
		Description:             manifest.Description,
		RawText:                 strings.Join(rawSentences, "\n"),
		Sentences:               rawSentences,
		SentenceCount:           len(manifest.Sentences),
		ImageCount:              imgCount,
		LinesPerImage:           linesRatio,
		CoverURL:                coverURL,
		AnimationURL:            localAnimURL,
		AnimationDownloadStatus: animationDownloadStatus,
		AnimationDownloadError:  animationDownloadError,
		ImageURLs:               imageURLs,
		Source:                  sourceUsed,
	}, nil
}

func (s *Server) fetchAndImportLatestStoryFromGist() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _ = s.pullAndImportStoryFromGist(ctx, false)
}

func (s *Server) handleAdminGistPull(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if statusCode, storageErr := s.verifyStorageWritable(); storageErr != nil {
		writeError(w, statusCode, storageErr.Error())
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	res, err := s.pullAndImportStoryFromGist(ctx, req.Force)
	if err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) {
			writeError(w, statusErr.statusCode, statusErr.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAdminImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if statusCode, storageErr := s.verifyStorageWritable(); storageErr != nil {
		writeError(w, statusCode, storageErr.Error())
		return
	}

	maxBytes := s.maxUploadBytes()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)

	contentType := r.Header.Get("Content-Type")
	if strings.Contains(contentType, "application/json") {
		var m content.StoryManifest
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			if isMaxBytesErr(err) {
				writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("manifest exceeds maximum upload limit (%d MB)", s.cfg.UploadMaxMB))
				return
			}
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid manifest json: %v", err))
			return
		}
		if err := s.importer.SaveManifest(r.Context(), &m); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		go s.precacheStoryVersionAudio(m.VersionID)
		writeJSON(w, http.StatusOK, map[string]any{
			"imported_story_id":   m.StoryID,
			"imported_version_id": m.VersionID,
			"sentence_count":      len(m.Sentences),
		})
		return
	}

	memLimit := int64(16 << 20)
	if maxBytes < memLimit {
		memLimit = maxBytes
	}
	if err := r.ParseMultipartForm(memLimit); err != nil {
		if isMaxBytesErr(err) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("package exceeds maximum upload limit (%d MB)", s.cfg.UploadMaxMB))
			return
		}
		writeError(w, http.StatusBadRequest, fmt.Sprintf("parse multipart form: %v", err))
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	file, _, err := r.FormFile("package")
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing 'package' file field")
		return
	}
	defer func() { _ = file.Close() }()

	tmpFile, err := os.CreateTemp(s.cfg.TmpDir(), "import_*.zip")
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("create temp file in %s: %v", s.cfg.TmpDir(), err))
		return
	}
	tmpPath := tmpFile.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if _, err := io.Copy(tmpFile, file); err != nil {
		_ = tmpFile.Close()
		if isMaxBytesErr(err) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("package exceeds maximum upload limit (%d MB)", s.cfg.UploadMaxMB))
			return
		}
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("write temp zip: %v", err))
		return
	}
	_ = tmpFile.Close()

	manifest, err := s.importer.ImportZip(r.Context(), tmpPath)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	go s.precacheStoryVersionAudio(manifest.VersionID)

	writeJSON(w, http.StatusOK, map[string]any{
		"imported_story_id":   manifest.StoryID,
		"imported_version_id": manifest.VersionID,
		"sentence_count":      len(manifest.Sentences),
	})
}

func (s *Server) handleAdminExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	format := r.URL.Query().Get("format")
	if format == "sqlite" {
		backupPath, err := s.jobs.RunBackup(r.Context(), time.Now())
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(backupPath)))
		http.ServeFile(w, r, backupPath)
		return
	}

	exportData, err := s.buildJSONExport(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, exportData)
}

func (s *Server) handleAdminEventValidity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPatch {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/events/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) != 2 || parts[1] != "validity" || parts[0] == "" {
		writeError(w, http.StatusNotFound, "expected /api/v1/admin/events/:id/validity")
		return
	}
	eventID := parts[0]

	var req struct {
		IsValid bool   `json:"is_valid"`
		Reason  string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.events.MarkCharacterEventValidity(r.Context(), eventID, req.IsValid, req.Reason); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"event_id": eventID, "is_valid": req.IsValid})
}

func (s *Server) buildJSONExport(ctx context.Context) (map[string]any, error) {
	out := map[string]any{
		"exported_at": time.Now().UTC().Format(time.RFC3339),
	}
	childrenRows, err := s.db.QueryContext(ctx, "SELECT id, name, COALESCE(avatar, ''), created_at FROM children")
	if err != nil {
		return nil, err
	}
	defer func() { _ = childrenRows.Close() }()
	var children []map[string]any
	for childrenRows.Next() {
		var id, name, avatar, createdAt string
		if err := childrenRows.Scan(&id, &name, &avatar, &createdAt); err != nil {
			return nil, err
		}
		children = append(children, map[string]any{"id": id, "name": name, "avatar": avatar, "created_at": createdAt})
	}
	out["children"] = children

	sessRows, err := s.db.QueryContext(ctx, "SELECT id, child_id, story_version_id, mode, status, COALESCE(end_reason, ''), current_sentence_index, started_at, COALESCE(ended_at, '') FROM reading_sessions")
	if err != nil {
		return nil, err
	}
	defer func() { _ = sessRows.Close() }()
	var sessions []map[string]any
	for sessRows.Next() {
		var id, childID, svID, mode, status, endReason, startedAt, endedAt string
		var idx int
		if err := sessRows.Scan(&id, &childID, &svID, &mode, &status, &endReason, &idx, &startedAt, &endedAt); err != nil {
			return nil, err
		}
		sessions = append(sessions, map[string]any{
			"id": id, "child_id": childID, "story_version_id": svID, "mode": mode,
			"status": status, "end_reason": endReason, "current_sentence_index": idx,
			"started_at": startedAt, "ended_at": endedAt,
		})
	}
	out["reading_sessions"] = sessions

	ceRows, err := s.db.QueryContext(ctx, "SELECT id, sentence_view_id, token_id, character, pinyin_played, clicked_at, is_valid, COALESCE(invalid_reason, '') FROM character_events")
	if err != nil {
		return nil, err
	}
	defer func() { _ = ceRows.Close() }()
	var charEvents []map[string]any
	for ceRows.Next() {
		var id, svID, tokID, ch, py, clickedAt, reason string
		var valid int
		if err := ceRows.Scan(&id, &svID, &tokID, &ch, &py, &clickedAt, &valid, &reason); err != nil {
			return nil, err
		}
		charEvents = append(charEvents, map[string]any{
			"id": id, "sentence_view_id": svID, "token_id": tokID, "character": ch,
			"pinyin_played": py, "clicked_at": clickedAt, "is_valid": valid == 1, "invalid_reason": reason,
		})
	}
	out["character_events"] = charEvents
	return out, nil
}

func (s *Server) handleAdminUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	mirror := r.URL.Query().Get("mirror_url")
	res, err := s.updater.CheckUpdate(r.Context(), mirror)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAdminUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		MirrorURL string `json:"mirror_url"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)

	res, err := s.updater.ApplyUpdate(r.Context(), req.MirrorURL)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	if res.Status == "restarting" {
		s.updater.SpawnRestartAndRollbackWatchdog(res.ExePath, res.NewVersion)
	}
}

func isPunctuationChar(ch string) bool {
	switch ch {
	case "，", "。", "！", "？", "、", "：", "；", "“", "”", "‘", "’", "（", "）", ",", ".", "!", "?", ":", ";":
		return true
	}
	return false
}

func (s *Server) isRealMediaAudio(audioURL string) bool {
	u := strings.TrimSpace(audioURL)
	if u == "" || !strings.HasPrefix(u, "/media/") {
		return false
	}
	rel := strings.TrimPrefix(u, "/media/")
	if strings.Contains(rel, "..") {
		return false
	}
	full := filepath.Join(s.cfg.MediaDir(), filepath.FromSlash(rel))
	st, err := os.Stat(full)
	if err != nil || st.IsDir() || st.Size() <= 512 {
		return false
	}
	return true
}

func normalizeTTSLanguage(language string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(language)), "en") {
		return "en"
	}
	return "zh"
}

func ttsAudioCandidates(text, language string) []string {
	escaped := url.QueryEscape(text)
	if normalizeTTSLanguage(language) == "en" {
		return []string{
			"https://dict.youdao.com/dictvoice?le=eng&audio=" + escaped,
			"https://fanyi.baidu.com/gettts?lan=en&spd=4&source=web&text=" + escaped,
		}
	}
	return []string{
		"https://dict.youdao.com/dictvoice?le=zh&audio=" + escaped,
		"https://fanyi.baidu.com/gettts?lan=zh&spd=4&source=web&text=" + escaped,
	}
}

func (s *Server) ensureTTSAudioCached(ctx context.Context, text, language string) (string, string, error) {
	text = strings.TrimSpace(text)
	if text == "" || len([]rune(text)) > 200 {
		return "", "", errors.New("invalid text")
	}

	language = normalizeTTSLanguage(language)
	cacheKey := text
	if language == "en" {
		cacheKey = "en\x00" + text
	}
	sum := sha256.Sum256([]byte(cacheKey))
	cacheName := "tts_" + hex.EncodeToString(sum[:8]) + ".mp3"
	audioDir := filepath.Join(s.cfg.MediaDir(), "audio")
	_ = os.MkdirAll(audioDir, 0o755)
	cachePath := filepath.Join(audioDir, cacheName)
	mediaURL := "/media/audio/" + cacheName

	if st, err := os.Stat(cachePath); err == nil && st.Size() > 512 {
		return mediaURL, cachePath, nil
	}

	candidates := ttsAudioCandidates(text, language)

	reqCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	client := &http.Client{Timeout: 2500 * time.Millisecond}
	ch := make(chan []byte, len(candidates))

	for _, u := range candidates {
		go func(targetURL string) {
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
			if err != nil {
				ch <- nil
				return
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Linux; x86_64) AppleWebKit/537.36")
			resp, err := client.Do(req)
			if err != nil {
				ch <- nil
				return
			}
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
			_ = resp.Body.Close()
			if readErr == nil && resp.StatusCode == http.StatusOK && len(data) > 512 {
				ch <- data
				return
			}
			ch <- nil
		}(u)
	}

	for i := 0; i < len(candidates); i++ {
		data := <-ch
		if len(data) > 512 {
			cancel()
			_ = os.WriteFile(cachePath, data, 0o644)
			return mediaURL, cachePath, nil
		}
	}
	return "", "", errors.New("tts upstream unavailable")
}

func (s *Server) precacheStoryVersionAudio(versionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	sentRows, err := s.db.QueryContext(ctx, `
		SELECT id, text, COALESCE(audio_url, '')
		FROM story_sentences
		WHERE version_id = ?
		ORDER BY sequence_index ASC
	`, versionID)
	if err != nil {
		return
	}
	type sentItem struct {
		id, text, audioURL string
	}
	var sents []sentItem
	for sentRows.Next() {
		var it sentItem
		if err := sentRows.Scan(&it.id, &it.text, &it.audioURL); err == nil {
			sents = append(sents, it)
		}
	}
	_ = sentRows.Close()

	for _, st := range sents {
		if !s.isRealMediaAudio(st.audioURL) {
			if mediaURL, _, err := s.ensureTTSAudioCached(ctx, st.text, "zh-CN"); err == nil {
				_, _ = s.db.ExecContext(ctx, "UPDATE story_sentences SET audio_url = ? WHERE id = ?", mediaURL, st.id)
			}
		}
	}

	charRows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT st.character
		FROM sentence_tokens st
		JOIN story_sentences ss ON st.sentence_id = ss.id
		WHERE ss.version_id = ?
	`, versionID)
	if err != nil {
		return
	}
	var chars []string
	for charRows.Next() {
		var ch string
		if err := charRows.Scan(&ch); err == nil && !isPunctuationChar(ch) {
			chars = append(chars, ch)
		}
	}
	_ = charRows.Close()

	for _, ch := range chars {
		if mediaURL, _, err := s.ensureTTSAudioCached(ctx, ch, "zh-CN"); err == nil {
			_, _ = s.db.ExecContext(ctx, `
				UPDATE sentence_tokens
				SET audio_url = ?
				WHERE character = ? AND sentence_id IN (SELECT id FROM story_sentences WHERE version_id = ?)
			`, mediaURL, ch, versionID)
		}
	}
}

func (s *Server) precacheAllPublishedStories() {
	time.Sleep(2 * time.Second)
	rows, err := s.db.Query(`
		SELECT sv.id
		FROM story_versions sv
		JOIN stories s ON sv.story_id = s.id
		WHERE s.status = 'published' AND sv.status = 'published'
		ORDER BY sv.created_at DESC
	`)
	if err != nil {
		return
	}
	var vids []string
	for rows.Next() {
		var vid string
		if err := rows.Scan(&vid); err == nil {
			vids = append(vids, vid)
		}
	}
	_ = rows.Close()

	for _, vid := range vids {
		s.precacheStoryVersionAudio(vid)
	}
}

func (s *Server) handleTTS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method notAllowed")
		return
	}
	text := strings.TrimSpace(r.URL.Query().Get("text"))
	if text == "" || len([]rune(text)) > 200 {
		writeError(w, http.StatusBadRequest, "valid text required")
		return
	}

	language := normalizeTTSLanguage(r.URL.Query().Get("lang"))
	_, cachePath, err := s.ensureTTSAudioCached(r.Context(), text, language)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeFile(w, r, cachePath)
}

func countReadableChars(text string) int {
	n := 0
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			n++
		}
	}
	return n
}

// computeEffectivePageReadingMs 按自定义规则计算单页有效阅读时长（毫秒）：
// - 非标点字符每字基准 1 秒，标点不计时间
// - 被点击过的字按“连点前两次加时间”：每个字前两次点击每次 +6 秒（第 1 次点击变为 7 秒，第 2 次变为 13 秒，第 3 次起不再加时）
// - 扣除本页整句朗读音频播放时长后得到净阅读停留时长
// - 净停留 > 基准上限：按基准上限计；净停留 < 基准上限一半：计 0
func computeEffectivePageReadingMs(dwellMs, sentenceAudioMs int64, charCount, cappedCharClicks int) int64 {
	targetMs := int64(charCount)*1000 + int64(cappedCharClicks)*6000
	if targetMs <= 0 {
		return 0
	}
	readingStayMs := dwellMs - sentenceAudioMs
	if readingStayMs <= 0 {
		return 0
	}
	if readingStayMs*2 < targetMs {
		return 0
	}
	if readingStayMs > targetMs {
		return targetMs
	}
	return readingStayMs
}

func (s *Server) computeSessionReadingMs(ctx context.Context, sessionID string) (int64, int) {
	totalEffectiveMs, viewCount, _ := s.computeSessionReadingStats(ctx, sessionID)
	return totalEffectiveMs, viewCount
}

func (s *Server) computeSessionReadingStats(ctx context.Context, sessionID string) (int64, int, int) {
	cappedClicksByView := make(map[string]int)
	ceRows, ceErr := s.db.QueryContext(ctx, `
		SELECT ce.sentence_view_id, ce.token_id, COUNT(*)
		FROM character_events ce
		JOIN sentence_views svw ON svw.id = ce.sentence_view_id
		WHERE svw.session_id = ? AND ce.is_valid = 1
		GROUP BY ce.sentence_view_id, ce.token_id
	`, sessionID)
	if ceErr == nil {
		for ceRows.Next() {
			var svID, tokID string
			var cnt int
			if err := ceRows.Scan(&svID, &tokID, &cnt); err != nil {
				continue
			}
			if cnt > 2 {
				cnt = 2
			}
			cappedClicksByView[svID] += cnt
		}
		_ = ceRows.Close()
	}

	svRows, svErr := s.db.QueryContext(ctx, `
		SELECT svw.id,
			svw.sentence_id,
			svw.is_valid,
			svw.dwell_time_ms,
			COALESCE(ss.text, ''),
				COALESCE((
					SELECT SUM(CASE WHEN ae.play_duration_ms > 0 THEN ae.play_duration_ms ELSE 0 END)
					FROM audio_events ae
					WHERE ae.sentence_view_id = svw.id AND ae.audio_type = 'sentence'
				), 0) AS sentence_audio_ms,
				COALESCE((
					SELECT image_fullscreen_ms
					FROM sentence_view_image_times
					WHERE sentence_view_id = svw.id
				), 0) AS image_fullscreen_ms
		FROM sentence_views svw
		LEFT JOIN story_sentences ss ON ss.id = svw.sentence_id
		WHERE svw.session_id = ?
	`, sessionID)
	if svErr != nil {
		return 0, 0, 0
	}
	defer func() { _ = svRows.Close() }()

	var totalEffectiveMs int64
	viewCount := 0
	effectiveSentences := make(map[string]struct{})
	for svRows.Next() {
		var svID, sentenceID, text string
		var isValid int
		var dwellMs, sentenceAudioMs, imageFullscreenMs int64
		if err := svRows.Scan(&svID, &sentenceID, &isValid, &dwellMs, &text, &sentenceAudioMs, &imageFullscreenMs); err != nil {
			continue
		}
		viewCount++
		charCount := countReadableChars(text)
		cappedClicks := cappedClicksByView[svID]
		pageMs := computeEffectivePageReadingMs(dwellMs, sentenceAudioMs, charCount, cappedClicks)
		pageMs -= imageFullscreenMs
		if pageMs < 0 {
			pageMs = 0
		}
		if isValid == 1 {
			totalEffectiveMs += pageMs
		}
		if isValid == 1 && pageMs > 0 && sentenceID != "" {
			effectiveSentences[sentenceID] = struct{}{}
		}
	}
	return totalEffectiveMs, viewCount, len(effectiveSentences)
}

func (s *Server) countSessionCharacterTaps(ctx context.Context, sessionID string) int {
	var count int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM character_events ce
		JOIN sentence_views sv ON sv.id = ce.sentence_view_id
		WHERE sv.session_id = ? AND ce.is_valid = 1
	`, sessionID).Scan(&count); err != nil {
		return 0
	}
	return count
}

func (s *Server) sessionCharacterTapTexts(ctx context.Context, sessionID string) []readingQueryTextMetric {
	results := make([]readingQueryTextMetric, 0)
	rows, err := s.db.QueryContext(ctx, `
		SELECT TRIM(ce.character) AS query_text, COUNT(*) AS tap_count
		FROM character_events ce
		JOIN sentence_views sv ON sv.id = ce.sentence_view_id
		WHERE sv.session_id = ? AND ce.is_valid = 1
		GROUP BY query_text
		ORDER BY tap_count DESC, query_text COLLATE NOCASE ASC
	`, sessionID)
	if err != nil {
		return results
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var metric readingQueryTextMetric
		if err := rows.Scan(&metric.Text, &metric.Count); err != nil {
			continue
		}
		results = append(results, metric)
	}
	return results
}

func (s *Server) handleAdminReadingSessionSubroutes(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/admin/sessions/"), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] != "reading-confirmation" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	sessionID := parts[0]
	var req struct {
		IsActualReading *bool `json:"is_actual_reading"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	var exists int
	if err := s.db.QueryRowContext(r.Context(), "SELECT 1 FROM reading_sessions WHERE id = ?", sessionID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "reading session not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if req.IsActualReading == nil {
		if _, err := s.db.ExecContext(r.Context(), "DELETE FROM reading_session_reading_confirmations WHERE session_id = ?", sessionID); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		value := 0
		if *req.IsActualReading {
			value = 1
		}
		if _, err := s.db.ExecContext(r.Context(), `
			INSERT INTO reading_session_reading_confirmations (session_id, is_actual_reading, confirmed_at)
			VALUES (?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(session_id) DO UPDATE SET
				is_actual_reading = excluded.is_actual_reading,
				confirmed_at = CURRENT_TIMESTAMP
		`, sessionID, value); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"session_id":                      sessionID,
		"parent_confirmed_actual_reading": req.IsActualReading,
	})
}
