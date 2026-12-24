package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"reader/server/internal/config"
	"reader/server/internal/db"
)

func newTestServer(t *testing.T, guardianPin string) *Server {
	t.Helper()
	tmpDir := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = tmpDir
	cfg.GuardianPin = guardianPin
	cfg.MinFreeDiskMB = 1

	conn, err := db.Open(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return NewServer(cfg, conn, nil)
}

func seedTestStory(t *testing.T, srv *Server, storyID string) {
	t.Helper()
	_, err := srv.db.Exec(
		`INSERT INTO stories (id, title, theme, description, cover_url, status) VALUES (?, ?, ?, ?, '', 'published')`,
		storyID, "测试故事", "探险", "测试描述",
	)
	if err != nil {
		t.Fatalf("seed story: %v", err)
	}
}

func seedPromptVocabulary(t *testing.T, srv *Server, storyID, character, pinyin, word string) {
	t.Helper()
	seedTestStory(t, srv, storyID)
	versionID := storyID + "_v1"
	sentenceID := storyID + "_sentence"
	sessionID := storyID + "_session"
	viewID := storyID + "_view"
	tokenID := storyID + "_token"
	if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES (?, ?, 1, ?, ?, 'published')`, versionID, storyID, word, "chk_"+storyID); err != nil {
		t.Fatalf("seed prompt vocabulary version: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES (?, ?, 0, ?)`, sentenceID, versionID, word); err != nil {
		t.Fatalf("seed prompt vocabulary sentence: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO sentence_tokens (id, sentence_id, token_index, character, pinyin, word, word_index) VALUES (?, ?, 0, ?, ?, ?, 0)`, tokenID, sentenceID, character, pinyin, word); err != nil {
		t.Fatalf("seed prompt vocabulary token: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status, pinyin_hint_enabled) VALUES (?, 'child_default_liuliu', ?, 'solo', 'completed', 0)`, sessionID, versionID); err != nil {
		t.Fatalf("seed prompt vocabulary session: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES (?, ?, ?, ?, 5000, 1)`, viewID, sessionID, sentenceID, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatalf("seed prompt vocabulary view: %v", err)
	}
}

func buildAnimationUploadReq(t *testing.T, storyID, pin, filename string, payload []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("animation", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/stories/"+storyID+"/animation", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("X-Guardian-Pin", pin)
	return req
}

func mediaURLToDiskPath(srv *Server, mediaURL string) string {
	rel := strings.TrimPrefix(mediaURL, "/media/")
	return filepath.Join(srv.cfg.MediaDir(), filepath.FromSlash(rel))
}

func TestRequireGuardianPINNeverBypassesWhenEmpty(t *testing.T) {
	srv := newTestServer(t, "")
	handler := srv.Routes()

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/gist-pull", bytes.NewReader([]byte(`{}`)))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized when GuardianPin is empty, got %d", rec.Code)
	}
}

func TestValidatePublicRemoteImageURLBlocksSSRF(t *testing.T) {
	blocked := []string{
		"http://example.com/a.png",
		"https://127.0.0.1/a.png",
		"https://localhost/a.png",
		"https://192.168.1.1/a.png",
		"https://10.0.0.1/a.png",
		"https://172.16.0.1/a.png",
		"https://169.254.169.254/latest/meta-data/",
		"https://100.100.100.100/a.png",
		"https://[::1]/a.png",
		"https://router.lan/a.png",
		"file:///etc/passwd",
	}
	for _, u := range blocked {
		if _, err := validatePublicRemoteImageURL(u, false); err == nil {
			t.Errorf("expected SSRF URL %q to be rejected", u)
		}
	}

	if _, err := validatePublicRemoteImageURL("https://gist.githubusercontent.com/houalibaba/aa/raw/ch1.png", false); err != nil {
		t.Errorf("expected public https URL to be allowed: %v", err)
	}

	if !isBlockedOrPrivateIP(net.ParseIP("100.64.0.1")) || !isBlockedOrPrivateIP(net.ParseIP("127.0.0.1")) || !isBlockedOrPrivateIP(net.ParseIP("fe80::1")) {
		t.Error("expected CGNAT, loopback, and link-local IPs to be blocked")
	}
}

func TestGistPullRejectsUnsafeStoryIDAndDistributesImages(t *testing.T) {
	srv := newTestServer(t, "1234")
	markerPath := filepath.Join(srv.cfg.DataDir, config.MountMarkerFile)
	if err := os.WriteFile(markerPath, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write mount marker: %v", err)
	}

	mode := "traversal"
	mockGist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == "traversal" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"files": map[string]any{
					"next_story.json": map[string]any{
						"content": `{"version":"2026111701","story_id":"../../etc/pwn","title":"Bad","sentences":["第一句。","第二句。"]}`,
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"files": map[string]any{
				"next_story.json": map[string]any{
					"content": `{"version":"2026111702","story_id":"story_safe_01","title":"安全故事","sentences":["第一句。","第二句。","第三句。","第四句。"],"image_urls":["http://127.0.0.1:9999/ssrf.png"]}`,
				},
			},
		})
	}))
	defer mockGist.Close()

	srv.gistAPIBaseURL = mockGist.URL
	srv.gistRawBaseURL = mockGist.URL
	handler := srv.Routes()

	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/admin/gist-pull", bytes.NewReader([]byte(`{"force":true}`)))
	req1.Header.Set("X-Guardian-Pin", "1234")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsafe story_id, got %d: %s", rec1.Code, rec1.Body.String())
	}

	mode = "valid"
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/admin/gist-pull", bytes.NewReader([]byte(`{"force":true}`)))
	req2.Header.Set("X-Guardian-Pin", "1234")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for valid gist pull, got %d: %s", rec2.Code, rec2.Body.String())
	}
}

func TestGistPullKeepsCoverSeparateFromBodyImages(t *testing.T) {
	srv := newTestServer(t, "1234")
	markerPath := filepath.Join(srv.cfg.DataDir, config.MountMarkerFile)
	if err := os.WriteFile(markerPath, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write mount marker: %v", err)
	}

	const pngBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	pngBytes, err := base64.StdEncoding.DecodeString(pngBase64)
	if err != nil {
		t.Fatalf("decode test cover PNG: %v", err)
	}
	var gistContent string
	mockGist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cover.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"files": map[string]any{
				"next_story.json": map[string]any{"content": gistContent},
				"cover.png":       map[string]any{"raw_url": "http://" + r.Host + "/cover.png"},
			},
		})
	}))
	defer mockGist.Close()
	srv.gistAPIBaseURL = mockGist.URL
	srv.gistRawBaseURL = mockGist.URL
	srv.allowLoopbackImageFetch = true

	legacyVersion := "20261215010101"
	legacyID := "story_cover_legacy"
	gistContent = `{"version":"` + legacyVersion + `","story_id":"` + legacyID + `","title":"兼容旧封面","sentences":["第一句。","第二句。","第三句。","第四句。"],"image_urls":["data:image/png;base64,` + pngBase64 + `","data:image/png;base64,` + pngBase64 + `","data:image/png;base64,` + pngBase64 + `","data:image/png;base64,` + pngBase64 + `"]}`
	legacyResult, err := srv.pullAndImportStoryFromGist(context.Background(), false)
	if err != nil {
		t.Fatalf("import legacy Gist story: %v", err)
	}
	if legacyResult.Status != "imported" || len(legacyResult.ImageURLs) != 4 {
		t.Fatalf("expected legacy import to retain four body image slots, got %+v", legacyResult)
	}
	if legacyResult.CoverURL != legacyResult.ImageURLs[0] {
		t.Fatalf("legacy payload without cover_url should keep first body image as fallback cover, got cover=%q body=%q", legacyResult.CoverURL, legacyResult.ImageURLs[0])
	}

	coverVersion := "20261215010102"
	coverID := "story_cover_independent"
	gistContent = `{"version":"` + coverVersion + `","story_id":"` + coverID + `","title":"独立封面故事","sentences":["第一句。","第二句。","第三句。","第四句。"],"cover_url":"` + mockGist.URL + `/cover.png","image_urls":["data:image/png;base64,` + pngBase64 + `","data:image/png;base64,` + pngBase64 + `","data:image/png;base64,` + pngBase64 + `","data:image/png;base64,` + pngBase64 + `"]}`
	coverResult, err := srv.pullAndImportStoryFromGist(context.Background(), false)
	if err != nil {
		t.Fatalf("import Gist story with independent cover: %v", err)
	}
	if coverResult.Status != "imported" || len(coverResult.ImageURLs) != 4 {
		t.Fatalf("expected four unchanged body image slots, got %+v", coverResult)
	}
	if coverResult.CoverURL == "" || coverResult.CoverURL == coverResult.ImageURLs[0] || !strings.Contains(coverResult.CoverURL, "/cover.png") {
		t.Fatalf("expected a dedicated cover file distinct from the first body image, got cover=%q body=%q", coverResult.CoverURL, coverResult.ImageURLs[0])
	}
	bodyImageURLs := append([]string(nil), coverResult.ImageURLs...)

	updatedResult, err := srv.pullAndImportStoryFromGist(context.Background(), false)
	if err != nil {
		t.Fatalf("refresh already-imported Gist cover: %v", err)
	}
	if updatedResult.Status != "already_imported" || updatedResult.CoverURL == updatedResult.ImageURLs[0] {
		t.Fatalf("expected already-imported story to expose an independent cover, got %+v", updatedResult)
	}
	if strings.Join(updatedResult.ImageURLs, "\n") != strings.Join(bodyImageURLs, "\n") {
		t.Fatalf("cover refresh changed body image assignments: before=%v after=%v", bodyImageURLs, updatedResult.ImageURLs)
	}

	var storedCoverURL string
	if err := srv.db.QueryRow(`SELECT cover_url FROM stories WHERE id = ?`, coverID).Scan(&storedCoverURL); err != nil {
		t.Fatalf("query stored independent cover: %v", err)
	}
	if storedCoverURL != updatedResult.CoverURL {
		t.Fatalf("stored cover URL = %q, import result cover URL = %q", storedCoverURL, updatedResult.CoverURL)
	}
	coverBytes, err := os.ReadFile(mediaURLToDiskPath(srv, storedCoverURL))
	if err != nil {
		t.Fatalf("read saved independent cover: %v", err)
	}
	if string(coverBytes) == "" {
		t.Fatal("saved independent cover is empty")
	}
}

func TestGistPullRequiresMountMarkerBeforeWriting(t *testing.T) {
	srv := newTestServer(t, "1234")
	markerPath := filepath.Join(srv.cfg.DataDir, config.MountMarkerFile)
	dropDuringFetch := false

	mockGist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if dropDuringFetch {
			_ = os.Remove(markerPath)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"files": map[string]any{
				"next_story.json": map[string]any{
					"content": `{"version":"2026112001","story_id":"story_gist_mount","title":"外接盘检查","sentences":["第一句。","第二句。"],"images":["data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="]}`,
				},
			},
		})
	}))
	defer mockGist.Close()

	srv.gistAPIBaseURL = mockGist.URL
	srv.gistRawBaseURL = mockGist.URL
	handler := srv.Routes()

	// 1. 入口处缺少 .reader-disk 时直接拒绝（503），不写图片也不写数据库
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/admin/gist-pull", bytes.NewReader([]byte(`{"force":true}`)))
	req1.Header.Set("X-Guardian-Pin", "1234")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when .reader-disk missing before gist pull, got %d: %s", rec1.Code, rec1.Body.String())
	}

	// 2. 拉取途中外接盘掉线（模拟 HTTP 拉取后标记消失）：写图片和入库前复查必须拒绝（503）
	if err := os.WriteFile(markerPath, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write mount marker: %v", err)
	}
	dropDuringFetch = true
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/admin/gist-pull", bytes.NewReader([]byte(`{"force":true}`)))
	req2.Header.Set("X-Guardian-Pin", "1234")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when .reader-disk disappears mid-gist-pull, got %d: %s", rec2.Code, rec2.Body.String())
	}

	if _, err := os.Stat(filepath.Join(srv.cfg.MediaDir(), "stories", "story_gist_mount")); !os.IsNotExist(err) {
		t.Fatalf("expected no story media directory written when mount marker is missing")
	}
	var storyCount int
	if err := srv.db.QueryRow("SELECT COUNT(*) FROM stories WHERE id = 'story_gist_mount'").Scan(&storyCount); err != nil {
		t.Fatalf("query stories: %v", err)
	}
	if storyCount != 0 {
		t.Fatalf("expected 0 stories persisted when mount marker is missing, got %d", storyCount)
	}
}

func TestStoryAnimationUploadRequiresMountMarker(t *testing.T) {
	srv := newTestServer(t, "1234")
	srv.cfg.UploadMaxMB = 1
	seedTestStory(t, srv, "story_mount_01")
	handler := srv.Routes()

	req := buildAnimationUploadReq(t, "story_mount_01", "1234", "clip.mp4", bytes.Repeat([]byte("a"), 1024))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when .reader-disk marker missing, got %d: %s", rec.Code, rec.Body.String())
	}
	entries, _ := os.ReadDir(filepath.Join(srv.cfg.MediaDir(), "stories", "story_mount_01"))
	if len(entries) > 0 {
		t.Fatalf("expected no animation file written when mount marker is missing, found %d entries", len(entries))
	}
}

func TestStoryAnimationUploadRespectsLowLimitAndPreservesOldAnimation(t *testing.T) {
	srv := newTestServer(t, "1234")
	srv.cfg.UploadMaxMB = 1
	markerPath := filepath.Join(srv.cfg.DataDir, config.MountMarkerFile)
	if err := os.WriteFile(markerPath, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write mount marker: %v", err)
	}
	seedTestStory(t, srv, "story_limit_01")
	handler := srv.Routes()

	oldPayload := []byte("GIF89a-old-animation-bytes")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, buildAnimationUploadReq(t, "story_limit_01", "1234", "old.gif", oldPayload))
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid small animation, got %d: %s", rec1.Code, rec1.Body.String())
	}
	var resp1 struct {
		AnimationURL string `json:"animation_url"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil || resp1.AnimationURL == "" {
		t.Fatalf("invalid upload response: %s", rec1.Body.String())
	}

	oversized := bytes.Repeat([]byte("x"), 2*1024*1024)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, buildAnimationUploadReq(t, "story_limit_01", "1234", "big.mp4", oversized))
	if rec2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for 2MB upload under 1MB limit, got %d: %s", rec2.Code, rec2.Body.String())
	}

	oldPath := mediaURLToDiskPath(srv, resp1.AnimationURL)
	gotOld, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatalf("expected old animation to be preserved after rejected upload: %v", err)
	}
	if !bytes.Equal(gotOld, oldPayload) {
		t.Fatalf("old animation content was corrupted")
	}

	_ = os.Remove(markerPath)
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, buildAnimationUploadReq(t, "story_limit_01", "1234", "new.mp4", []byte("new-mp4")))
	if rec3.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after mount marker disappears at runtime, got %d: %s", rec3.Code, rec3.Body.String())
	}
}

func TestStoryAnimationReplaceSameExtAndDeletePreserveFileOnDBFailure(t *testing.T) {
	srv := newTestServer(t, "1234")
	markerPath := filepath.Join(srv.cfg.DataDir, config.MountMarkerFile)
	if err := os.WriteFile(markerPath, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write mount marker: %v", err)
	}
	seedTestStory(t, srv, "story_atomic_01")
	handler := srv.Routes()

	oldPayload := []byte("original-mp4-content-v1")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, buildAnimationUploadReq(t, "story_atomic_01", "1234", "v1.mp4", oldPayload))
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200 on initial mp4 upload, got %d: %s", rec1.Code, rec1.Body.String())
	}
	var resp1 struct {
		AnimationURL string `json:"animation_url"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil || resp1.AnimationURL == "" {
		t.Fatalf("invalid initial response: %s", rec1.Body.String())
	}
	oldPath := mediaURLToDiskPath(srv, resp1.AnimationURL)
	storyDir := filepath.Dir(oldPath)

	_, err := srv.db.Exec(`
		CREATE TRIGGER fail_animation_url_update
		BEFORE UPDATE OF animation_url ON stories
		BEGIN
			SELECT RAISE(ABORT, 'simulated db failure');
		END;
	`)
	if err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	newPayload := []byte("replacement-mp4-content-v2")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, buildAnimationUploadReq(t, "story_atomic_01", "1234", "v2.mp4", newPayload))
	if rec2.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when DB update fails on replace, got %d: %s", rec2.Code, rec2.Body.String())
	}
	gotOld, err := os.ReadFile(oldPath)
	if err != nil || !bytes.Equal(gotOld, oldPayload) {
		t.Fatalf("old mp4 was overwritten or lost on DB failure: err=%v got=%q", err, string(gotOld))
	}
	entries, _ := os.ReadDir(storyDir)
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 animation file after rollback, got %d", len(entries))
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/stories/story_atomic_01/animation", nil)
	delReq.Header.Set("X-Guardian-Pin", "1234")
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, delReq)
	if rec3.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when DB update fails on delete, got %d: %s", rec3.Code, rec3.Body.String())
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("animation file was deleted despite DB update failure: %v", err)
	}

	if _, err := srv.db.Exec(`DROP TRIGGER fail_animation_url_update;`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	delReq2 := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/stories/story_atomic_01/animation", nil)
	delReq2.Header.Set("X-Guardian-Pin", "1234")
	rec4 := httptest.NewRecorder()
	handler.ServeHTTP(rec4, delReq2)
	if rec4.Code != http.StatusOK {
		t.Fatalf("expected 200 on delete after trigger removed, got %d: %s", rec4.Code, rec4.Body.String())
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("expected animation file to be removed after successful DB update")
	}
}

func TestForgettingMetricsUsesLatestSeenTimeAndGraduates(t *testing.T) {
	now := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	tenDaysAgo := now.Add(-240 * time.Hour).Format(time.RFC3339)
	oneHourAgo := now.Add(-1 * time.Hour).Format(time.RFC3339)

	// 历史求助 4 次，但后续独立无求助读对 3 次且 1 小时前刚读过 -> 应毕业，保留率高，不再强制锁定 needs_support
	ret, retPct, _, _, activeNeeds := computeForgettingMetrics(4, 1, 4, 3, tenDaysAgo, oneHourAgo, now)
	if activeNeeds {
		t.Fatalf("expected graduated character to leave activeNeedsSupport, got ret=%.2f retPct=%d", ret, retPct)
	}
	if ret < 0.90 {
		t.Fatalf("expected graduated character recently seen to have high retention >= 0.90, got %.2f", ret)
	}

	// 同一字若 7 天未再阅读 -> 应按艾宾浩斯遗忘曲线自然回落到 0.78 以下重新进入复习队列
	sevenDaysAgo := now.Add(-168 * time.Hour).Format(time.RFC3339)
	retLater, _, _, _, _ := computeForgettingMetrics(4, 1, 4, 3, tenDaysAgo, sevenDaysAgo, now)
	if retLater >= 0.78 {
		t.Fatalf("expected graduated character after 7 days to drop below 0.78 on forgetting curve, got %.2f", retLater)
	}
}

func TestStoryPlanGraduatesOldHelpAndSurfacesForgettingCurve(t *testing.T) {
	srv := newTestServer(t, "1234")
	ctx := context.Background()
	now := time.Now().UTC()
	ts := func(hoursAgo float64) string {
		return now.Add(-time.Duration(hoursAgo * float64(time.Hour))).Format(time.RFC3339)
	}

	seedTestStory(t, srv, "story_fc_01")
	_, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('ver_fc_01', 'story_fc_01', 1, '旧新忘', 'chk_fc', 'published')`)
	if err != nil {
		t.Fatalf("seed version: %v", err)
	}
	for idx, row := range []struct{ sid, tid, ch, py string }{
		{"sent_old", "tok_old", "旧", "jiù"},
		{"sent_new", "tok_new", "新", "xīn"},
		{"sent_fgt", "tok_fgt", "忘", "wàng"},
	} {
		if _, err := srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES (?, 'ver_fc_01', ?, ?)`, row.sid, idx, row.ch); err != nil {
			t.Fatalf("seed sentence %s: %v", row.sid, err)
		}
		if _, err := srv.db.Exec(`INSERT INTO sentence_tokens (id, sentence_id, token_index, character, pinyin, word, word_index) VALUES (?, ?, 0, ?, ?, ?, 0)`, row.tid, row.sid, row.ch, row.py, row.ch); err != nil {
			t.Fatalf("seed token %s: %v", row.tid, err)
		}
	}
	if _, err := srv.db.Exec(`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status, pinyin_hint_enabled) VALUES ('sess_fc', 'child_default_liuliu', 'ver_fc_01', 'solo', 'completed', 0)`); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// 1. 「旧」：10 天前求助 4 次，近两天独立无求助读对 3 次 -> 毕业进入 familiar_anchors
	_, _ = srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES ('sv_old_h', 'sess_fc', 'sent_old', ?, 5000, 1)`, ts(240))
	for i := 0; i < 4; i++ {
		_, _ = srv.db.Exec(`INSERT INTO character_events (id, sentence_view_id, token_id, character, pinyin_played, clicked_at, is_valid) VALUES (?, 'sv_old_h', 'tok_old', '旧', 'jiù', ?, 1)`, "ce_old_"+string(rune('a'+i)), ts(240-0.01*float64(i+1)))
	}
	for i, h := range []float64{48, 24, 1} {
		_, _ = srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES (?, 'sess_fc', 'sent_old', ?, 5000, 1)`, "sv_old_ok_"+string(rune('a'+i)), ts(h))
	}

	// 2. 「新」：2 小时前求助 3 次 -> 应排在 review_targets 第一位
	_, _ = srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES ('sv_new_h', 'sess_fc', 'sent_new', ?, 5000, 1)`, ts(2))
	for i := 0; i < 3; i++ {
		_, _ = srv.db.Exec(`INSERT INTO character_events (id, sentence_view_id, token_id, character, pinyin_played, clicked_at, is_valid) VALUES (?, 'sv_new_h', 'tok_new', '新', 'xīn', ?, 1)`, "ce_new_"+string(rune('a'+i)), ts(2-0.01*float64(i+1)))
	}

	// 3. 「忘」：6 天前独立读过 3 次（0 次求助）-> 按艾宾浩斯遗忘曲线跌破 78% 应自动进入 review_targets
	for i, h := range []float64{152, 151, 150} {
		_, _ = srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES (?, 'sess_fc', 'sent_fgt', ?, 5000, 1)`, "sv_fgt_"+string(rune('a'+i)), ts(h))
	}

	plan, err := srv.buildChildStoryPlan(ctx, "child_default_liuliu")
	if err != nil {
		t.Fatalf("buildChildStoryPlan: %v", err)
	}

	hasReview := func(ch string) bool {
		for _, item := range plan.ReviewTargets {
			if item.Character == ch {
				return true
			}
		}
		return false
	}
	hasFamiliar := func(ch string) bool {
		for _, item := range plan.FamiliarAnchors {
			if item.Character == ch {
				return true
			}
		}
		return false
	}

	if hasReview("旧") || !hasFamiliar("旧") {
		t.Fatalf("expected 「旧」 to graduate to familiar_anchors; review=%v familiar=%v", plan.ReviewTargets, plan.FamiliarAnchors)
	}
	if len(plan.ReviewTargets) == 0 || plan.ReviewTargets[0].Character != "新" {
		t.Fatalf("expected 「新」 to be top review target, got %+v", plan.ReviewTargets)
	}
	if !hasReview("忘") {
		t.Fatalf("expected 「忘」 to re-enter review_targets via Ebbinghaus forgetting curve, got %+v", plan.ReviewTargets)
	}
}

func TestNewCandidatesUsesExpandedPoolAndSkipsUnreadStory(t *testing.T) {
	srv := newTestServer(t, "1234")
	ctx := context.Background()

	// 写入一篇已发布但孩子尚未读完的故事，包含原 30 字池最前面的「水」「火」「山」
	seedTestStory(t, srv, "story_unread_01")
	_, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('ver_unread_01', 'story_unread_01', 1, '水火山', 'chk_u1', 'published')`)
	if err != nil {
		t.Fatalf("seed version: %v", err)
	}
	_, _ = srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES ('sent_u1', 'ver_unread_01', 0, '水火山')`)
	for i, ch := range []string{"水", "火", "山"} {
		_, _ = srv.db.Exec(`INSERT INTO sentence_tokens (id, sentence_id, token_index, character, pinyin, word, word_index) VALUES (?, 'sent_u1', ?, ?, 'x', ?, 0)`, "tok_u_"+string(rune('a'+i)), i, ch, ch)
	}

	if len(gradedStarterPool) < 300 {
		t.Fatalf("expected expanded gradedStarterPool >= 300 chars, got %d", len(gradedStarterPool))
	}

	plan, err := srv.buildChildStoryPlan(ctx, "child_default_liuliu")
	if err != nil {
		t.Fatalf("buildChildStoryPlan: %v", err)
	}
	if len(plan.NewCandidates) == 0 {
		t.Fatalf("expected non-empty new_candidates")
	}
	for _, cand := range plan.NewCandidates {
		if cand.Character == "水" || cand.Character == "火" || cand.Character == "山" {
			t.Fatalf("expected unread story char %q to be skipped in new_candidates, got %+v", cand.Character, plan.NewCandidates)
		}
	}
}

func TestAllocateTargetBudgetStrictlyCapsTotal(t *testing.T) {
	makeTargets := func(n int) []planTarget {
		out := make([]planTarget, n)
		for i := 0; i < n; i++ {
			out[i] = planTarget{Character: string(rune('一' + i)), Urgency: float64(n - i)}
		}
		return out
	}

	// 边界样例：7 复习 + 4 观察，总预算 10 -> 必须严格封顶 10（7 复习 + 3 观察 + 0 新字）
	rev, obs, newQ := allocateTargetBudget(makeTargets(7), makeTargets(4), 10, 7, 4, 6)
	if len(rev) != 7 || len(obs) != 3 || newQ != 0 {
		t.Fatalf("expected 7+3+0=10, got %d+%d+%d", len(rev), len(obs), newQ)
	}
	if len(rev)+len(obs)+newQ > 10 {
		t.Fatalf("total budget exceeded 10: %d", len(rev)+len(obs)+newQ)
	}

	// 复习 10 + 观察 4，总预算 10 -> 复习封顶 7，观察 3，新字 0
	rev2, obs2, newQ2 := allocateTargetBudget(makeTargets(10), makeTargets(4), 10, 7, 4, 6)
	if len(rev2) != 7 || len(obs2) != 3 || newQ2 != 0 {
		t.Fatalf("expected 7+3+0=10 when both full, got %d+%d+%d", len(rev2), len(obs2), newQ2)
	}

	// 复习 2 + 观察 1，总预算 10 -> 新字受 maxNew=6 限制，总计 9 <= 10
	rev3, obs3, newQ3 := allocateTargetBudget(makeTargets(2), makeTargets(1), 10, 7, 4, 6)
	if len(rev3) != 2 || len(obs3) != 1 || newQ3 != 6 {
		t.Fatalf("expected 2+1+6=9, got %d+%d+%d", len(rev3), len(obs3), newQ3)
	}
}

func TestNewCandidatesExcludesScaffoldChars(t *testing.T) {
	srv := newTestServer(t, "1234")
	plan, err := srv.buildChildStoryPlan(context.Background(), "child_default_liuliu")
	if err != nil {
		t.Fatalf("buildChildStoryPlan: %v", err)
	}
	scaffold := buildScaffoldCharSet(foundationalScaffoldWords)
	for _, cand := range plan.NewCandidates {
		if scaffold[cand.Character] {
			t.Fatalf("expected scaffold char %q to be excluded from new_candidates", cand.Character)
		}
	}
}

func TestAutoPublishBlockedWhenDraftFailsValidation(t *testing.T) {
	srv := newTestServer(t, "1234")
	handler := srv.Routes()

	// 未配置 LLM 时降级为 5 句短模板，即便传入 auto_publish=true 也绝不允许自动发布
	body := `{"child_id":"child_default_liuliu","theme":"勇气与探索（森林过河）","auto_publish":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/auto-generate-story", strings.NewReader(body))
	req.Header.Set("X-Guardian-Pin", "1234")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Published          bool   `json:"published"`
		AutoPublishBlocked bool   `json:"auto_publish_blocked"`
		Generator          string `json:"generator"`
		Validation         *struct {
			Passed bool `json:"passed"`
		} `json:"validation"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Published {
		t.Fatalf("expected short template draft NOT to be auto-published")
	}
	if !resp.AutoPublishBlocked {
		t.Fatalf("expected auto_publish_blocked=true")
	}
	if resp.Validation == nil || resp.Validation.Passed {
		t.Fatalf("expected validation.passed=false for short template")
	}
	var storyCount int
	_ = srv.db.QueryRow("SELECT COUNT(*) FROM stories").Scan(&storyCount)
	if storyCount != 0 {
		t.Fatalf("expected 0 published stories in DB, got %d", storyCount)
	}
}

func TestGistPromptSyncRetriesRecordsStatusAndRedactsChildName(t *testing.T) {
	srv := newTestServer(t, "1234")
	srv.gistSyncBackoff = time.Millisecond

	seedTestStory(t, srv, "story_gist_sync")
	_, _ = srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('ver_gs', 'story_gist_sync', 1, '测试', 'chk_gs', 'published')`)
	_, _ = srv.db.Exec(`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status, pinyin_hint_enabled) VALUES ('sess_gs', 'child_default_liuliu', 'ver_gs', 'solo', 'completed', 0)`)
	nowStr := time.Now().UTC().Format(time.RFC3339)
	longSentence := strings.Repeat("测", 90)
	for i := 0; i < 7; i++ {
		sid := "sent_gs_" + string(rune('a'+i))
		svID := "sv_gs_" + string(rune('a'+i))
		_, _ = srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES (?, 'ver_gs', ?, ?)`, sid, i, longSentence)
		_, _ = srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES (?, 'sess_gs', ?, ?, 90000, 1)`, svID, sid, nowStr)
	}

	attempts := 0
	var lastPayload string
	mockGist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		var reqMap map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqMap)
		if files, ok := reqMap["files"].(map[string]any); ok {
			if np, ok := files["next_prompt.md"].(map[string]any); ok {
				if c, ok := np["content"].(string); ok {
					lastPayload = c
				}
			}
		}
		if attempts == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("temporary error"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"aa8591c33578eb903d881cd133ec8fc3"}`))
	}))
	defer mockGist.Close()

	srv.gistAPIBaseURL = mockGist.URL
	t.Setenv("GITHUB_GIST_TOKEN", "test_token_only")

	srv.syncSessionPromptToGist("sess_gs", "completed", "finished")
	if attempts != 2 {
		t.Fatalf("expected 2 attempts (1 retry after 500), got %d", attempts)
	}
	if !srv.lastGistSyncStatus.Success || srv.lastGistSyncStatus.HTTPStatus != http.StatusOK {
		t.Fatalf("expected recorded success status, got %+v", srv.lastGistSyncStatus)
	}
	if strings.Contains(lastPayload, "child_name:") || strings.Contains(lastPayload, "session_id:") {
		t.Fatalf("expected child_name and session_id to be redacted from Gist metadata, got:\n%s", lastPayload)
	}
	firstVer := srv.lastGistSyncVersion
	srv.syncSessionPromptToGist("sess_gs", "completed", "finished")
	if attempts != 2 {
		t.Fatalf("expected unchanged prompt to skip another Gist upload, got %d requests", attempts)
	}
	if srv.lastGistSyncVersion != firstVer || !srv.lastGistSyncStatus.Unchanged {
		t.Fatalf("expected unchanged prompt to keep version %d, got version=%d status=%+v", firstVer, srv.lastGistSyncVersion, srv.lastGistSyncStatus)
	}
}

func TestGistPromptSyncPersistsInputAndBodyState(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "test.db")
	openServer := func() (*Server, func()) {
		conn, err := db.Open(dbPath)
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		srv := &Server{
			db:                     conn,
			promptAlgorithmVersion: childStoryPromptAlgorithmVersion,
			promptTemplateVersion:  childStoryPromptTemplateVersion,
			gistSyncBackoff:        time.Millisecond,
		}
		return srv, func() { _ = conn.Close() }
	}

	var patchRequests int
	var failPatch bool
	var gistBodies []string
	mockGist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		patchRequests++
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode PATCH payload: %v", err)
		}
		if files, ok := payload["files"].(map[string]any); ok {
			if prompt, ok := files["next_prompt.md"].(map[string]any); ok {
				if body, ok := prompt["content"].(string); ok {
					gistBodies = append(gistBodies, body)
				}
			}
		}
		if failPatch {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"aa8591c33578eb903d881cd133ec8fc3"}`))
	}))
	defer mockGist.Close()
	t.Setenv("GITHUB_GIST_TOKEN", "test_token_only")

	srv, closeDB := openServer()
	t.Cleanup(closeDB)
	srv.gistAPIBaseURL = mockGist.URL
	generated := 0
	srv.buildPromptPlanForSync = func(_ context.Context, childID string, inputs *childStoryPlanInputs) (*childStoryPlanResult, error) {
		generated++
		prompt := "baseline prompt"
		if len(inputs.Vocabulary) > 0 {
			prompt = "vocabulary prompt: " + inputs.Vocabulary[0].Character
		}
		return &childStoryPlanResult{ChildID: childID, StoryGenerationPrompt: prompt}, nil
	}

	_, firstStatus, err := srv.pushChildPromptToGist(context.Background(), "child_default_liuliu", "test")
	if err != nil || !firstStatus.Success || firstStatus.Unchanged {
		t.Fatalf("first sync should generate and upload: status=%+v err=%v", firstStatus, err)
	}
	if generated != 1 || patchRequests != 1 {
		t.Fatalf("first sync should generate once and PATCH once, generated=%d PATCHes=%d", generated, patchRequests)
	}
	firstState, err := srv.loadGistPromptSyncState(context.Background())
	if err != nil || firstState == nil {
		t.Fatalf("load initial state: state=%+v err=%v", firstState, err)
	}
	if firstState.PromptBody != "baseline prompt" || firstState.Version != firstStatus.Version {
		t.Fatalf("unexpected initial state: %+v", firstState)
	}
	closeDB()

	// Reopen the same SQLite database with a fresh Server. If input persistence works,
	// the generator below must never be reached for the unchanged input snapshot.
	srv, closeDB = openServer()
	t.Cleanup(closeDB)
	srv.gistAPIBaseURL = mockGist.URL
	srv.buildPromptPlanForSync = func(context.Context, string, *childStoryPlanInputs) (*childStoryPlanResult, error) {
		t.Fatal("generator called for unchanged persisted input")
		return nil, nil
	}
	_, unchangedStatus, err := srv.pushChildPromptToGist(context.Background(), "child_default_liuliu", "test")
	if err != nil || !unchangedStatus.Success || !unchangedStatus.Unchanged {
		t.Fatalf("unchanged input should skip generation and sync: status=%+v err=%v", unchangedStatus, err)
	}
	if patchRequests != 1 || unchangedStatus.Version != firstState.Version {
		t.Fatalf("unchanged input should retain version %d and avoid PATCH, status=%+v PATCHes=%d", firstState.Version, unchangedStatus, patchRequests)
	}

	// Algorithm changes are part of the input fingerprint even if the generated body is identical.
	generated = 0
	srv.promptAlgorithmVersion = "test-algorithm-v2"
	srv.buildPromptPlanForSync = func(_ context.Context, childID string, _ *childStoryPlanInputs) (*childStoryPlanResult, error) {
		generated++
		return &childStoryPlanResult{ChildID: childID, StoryGenerationPrompt: "baseline prompt"}, nil
	}
	_, sameBodyStatus, err := srv.pushChildPromptToGist(context.Background(), "child_default_liuliu", "test")
	if err != nil || !sameBodyStatus.Success || !sameBodyStatus.Unchanged {
		t.Fatalf("changed algorithm with identical body should persist as no-op: status=%+v err=%v", sameBodyStatus, err)
	}
	stateAfterAlgorithmChange, err := srv.loadGistPromptSyncState(context.Background())
	if err != nil || stateAfterAlgorithmChange == nil {
		t.Fatalf("load state after algorithm change: state=%+v err=%v", stateAfterAlgorithmChange, err)
	}
	if generated != 1 || patchRequests != 1 || stateAfterAlgorithmChange.InputHash == firstState.InputHash || stateAfterAlgorithmChange.Version != firstState.Version {
		t.Fatalf("algorithm change should regenerate, update input fingerprint, and retain version without PATCH: generated=%d PATCHes=%d state=%+v", generated, patchRequests, stateAfterAlgorithmChange)
	}

	// Vocabulary data changes the input and resulting body, so it must upload a new version.
	srv.buildPromptPlanForSync = func(_ context.Context, childID string, inputs *childStoryPlanInputs) (*childStoryPlanResult, error) {
		generated++
		prompt := "baseline prompt"
		if len(inputs.Vocabulary) > 0 {
			prompt = "vocabulary prompt: " + inputs.Vocabulary[0].Character
		}
		return &childStoryPlanResult{ChildID: childID, StoryGenerationPrompt: prompt}, nil
	}
	seedPromptVocabulary(t, srv, "story_prompt_vocab_change", "桥", "qiáo", "石桥")
	_, changedBodyStatus, err := srv.pushChildPromptToGist(context.Background(), "child_default_liuliu", "test")
	if err != nil || !changedBodyStatus.Success || changedBodyStatus.Unchanged {
		t.Fatalf("vocabulary change should produce a new synchronized body: status=%+v err=%v", changedBodyStatus, err)
	}
	stateAfterVocabularyChange, err := srv.loadGistPromptSyncState(context.Background())
	if err != nil || stateAfterVocabularyChange == nil {
		t.Fatalf("load state after vocabulary change: state=%+v err=%v", stateAfterVocabularyChange, err)
	}
	if stateAfterVocabularyChange.PromptBody != "vocabulary prompt: 桥" || stateAfterVocabularyChange.Version <= firstState.Version || patchRequests != 2 {
		t.Fatalf("vocabulary change should update body, version, and Gist exactly once: state=%+v PATCHes=%d", stateAfterVocabularyChange, patchRequests)
	}

	// A failed PATCH must leave the last successful snapshot intact for a later retry.
	srv.promptTemplateVersion = "test-template-v2"
	srv.buildPromptPlanForSync = func(_ context.Context, childID string, _ *childStoryPlanInputs) (*childStoryPlanResult, error) {
		return &childStoryPlanResult{ChildID: childID, StoryGenerationPrompt: "retry after PATCH failure"}, nil
	}
	failPatch = true
	_, failedPatchStatus, err := srv.pushChildPromptToGist(context.Background(), "child_default_liuliu", "test")
	if err != nil || failedPatchStatus.Success || failedPatchStatus.Attempts != 3 {
		t.Fatalf("expected failed PATCH with three attempts: status=%+v err=%v", failedPatchStatus, err)
	}
	stateAfterFailedPatch, err := srv.loadGistPromptSyncState(context.Background())
	if err != nil || stateAfterFailedPatch == nil || *stateAfterFailedPatch != *stateAfterVocabularyChange {
		t.Fatalf("failed PATCH must preserve previous state: before=%+v after=%+v err=%v", stateAfterVocabularyChange, stateAfterFailedPatch, err)
	}

	failPatch = false
	_, retryStatus, err := srv.pushChildPromptToGist(context.Background(), "child_default_liuliu", "test")
	if err != nil || !retryStatus.Success || retryStatus.Unchanged || patchRequests != 6 {
		t.Fatalf("retry should upload changed body after failed PATCH: status=%+v PATCHes=%d err=%v", retryStatus, patchRequests, err)
	}
	stateAfterRetry, err := srv.loadGistPromptSyncState(context.Background())
	if err != nil || stateAfterRetry == nil || stateAfterRetry.PromptBody != "retry after PATCH failure" || stateAfterRetry.Version <= stateAfterVocabularyChange.Version {
		t.Fatalf("successful retry should commit new state: state=%+v err=%v", stateAfterRetry, err)
	}

	// A persistence failure after a successful PATCH also leaves the saved snapshot unchanged.
	srv.promptTemplateVersion = "test-template-v3"
	srv.buildPromptPlanForSync = func(_ context.Context, childID string, _ *childStoryPlanInputs) (*childStoryPlanResult, error) {
		return &childStoryPlanResult{ChildID: childID, StoryGenerationPrompt: "retry after persistence failure"}, nil
	}
	if _, err := srv.db.Exec(`CREATE TRIGGER fail_gist_prompt_state_update BEFORE UPDATE ON gist_prompt_sync_state BEGIN SELECT RAISE(ABORT, 'forced persistence failure'); END`); err != nil {
		t.Fatalf("create state failure trigger: %v", err)
	}
	_, failedPersistenceStatus, err := srv.pushChildPromptToGist(context.Background(), "child_default_liuliu", "test")
	if err != nil || failedPersistenceStatus.Success || failedPersistenceStatus.HTTPStatus != http.StatusOK {
		t.Fatalf("expected Gist success but state persistence failure: status=%+v err=%v", failedPersistenceStatus, err)
	}
	stateAfterFailedPersistence, err := srv.loadGistPromptSyncState(context.Background())
	if err != nil || stateAfterFailedPersistence == nil || *stateAfterFailedPersistence != *stateAfterRetry {
		t.Fatalf("persistence failure must preserve previous state: before=%+v after=%+v err=%v", stateAfterRetry, stateAfterFailedPersistence, err)
	}
	if _, err := srv.db.Exec(`DROP TRIGGER fail_gist_prompt_state_update`); err != nil {
		t.Fatalf("drop state failure trigger: %v", err)
	}
	_, persistenceRetryStatus, err := srv.pushChildPromptToGist(context.Background(), "child_default_liuliu", "test")
	if err != nil || !persistenceRetryStatus.Success || persistenceRetryStatus.Unchanged {
		t.Fatalf("retry after persistence failure should sync and commit state: status=%+v err=%v", persistenceRetryStatus, err)
	}
	finalState, err := srv.loadGistPromptSyncState(context.Background())
	if err != nil || finalState == nil || finalState.PromptBody != "retry after persistence failure" || finalState.Version <= stateAfterRetry.Version {
		t.Fatalf("successful persistence retry should commit latest state: state=%+v err=%v", finalState, err)
	}
}

func TestGistPromptSyncRequiresCompletionAndMoreThanTenMinutes(t *testing.T) {
	srv := newTestServer(t, "1234")
	srv.gistSyncBackoff = time.Millisecond

	seedTestStory(t, srv, "story_gist_filter")
	if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('ver_gf', 'story_gist_filter', 1, '测试', 'chk_gf', 'published')`); err != nil {
		t.Fatalf("seed version: %v", err)
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	nextSequenceIndex := 0
	seedSession := func(sessID, mode, status string, viewCount, charsPerView, dwellMs int, valid bool) {
		t.Helper()
		if _, err := srv.db.Exec(
			`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status, pinyin_hint_enabled) VALUES (?, 'child_default_liuliu', 'ver_gf', ?, ?, 0)`,
			sessID, mode, status,
		); err != nil {
			t.Fatalf("seed session %s: %v", sessID, err)
		}
		validInt := 0
		if valid {
			validInt = 1
		}
		for i := 0; i < viewCount; i++ {
			sentenceID := "sent_" + sessID + "_" + string(rune('a'+i))
			viewID := "sv_" + sessID + "_" + string(rune('a'+i))
			sequenceIndex := nextSequenceIndex
			nextSequenceIndex++
			text := strings.Repeat("测", charsPerView)
			if _, err := srv.db.Exec(
				`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES (?, 'ver_gf', ?, ?)`,
				sentenceID, sequenceIndex, text,
			); err != nil {
				t.Fatalf("seed sentence %s: %v", sentenceID, err)
			}
			if _, err := srv.db.Exec(
				`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid, invalid_reason) VALUES (?, ?, ?, ?, ?, ?, '')`,
				viewID, sessID, sentenceID, nowStr, dwellMs, validInt,
			); err != nil {
				t.Fatalf("seed view %s: %v", viewID, err)
			}
		}
	}

	// 每页 30 个字、有效停留 30 秒：19 页低于阈值，20 页恰好十分钟。
	seedSession("sess_gf_under", "solo", "completed", 19, 30, 30000, true)
	seedSession("sess_gf_exact", "solo", "completed", 20, 30, 30000, true)
	// 超过十分钟但会话未完成或已放弃时不触发。
	seedSession("sess_gf_active", "solo", "active", 21, 30, 30000, true)
	seedSession("sess_gf_abandoned", "solo", "abandoned", 21, 30, 30000, true)
	// 超长的无效停留不能伪装成有效阅读时长。
	seedSession("sess_gf_invalid", "solo", "completed", 21, 30, 30000, false)
	// 即使视图标记有效，低于页面有效阅读基准的停留也不累计。
	seedSession("sess_gf_low_dwell", "solo", "completed", 21, 30, 14999, true)
	// 两种阅读模式完成且有效阅读超过十分钟，都应进入提示词同步。
	seedSession("sess_gf_solo", "solo", "completed", 21, 30, 30000, true)
	// 陪读模式也不应被单独排除。
	seedSession("sess_gf_accompanied", "accompanied", "completed", 21, 30, 30000, true)

	attempts := 0
	mockGist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"aa8591c33578eb903d881cd133ec8fc3"}`))
	}))
	defer mockGist.Close()

	srv.gistAPIBaseURL = mockGist.URL
	t.Setenv("GITHUB_GIST_TOKEN", "test_token_filter")

	for _, tc := range []struct {
		id, status, endReason string
	}{
		{"sess_gf_under", "completed", "finished"},
		{"sess_gf_exact", "completed", "finished"},
		{"sess_gf_active", "active", "finished"},
		{"sess_gf_abandoned", "abandoned", "user_exit"},
		{"sess_gf_invalid", "completed", "finished"},
		{"sess_gf_low_dwell", "completed", "finished"},
	} {
		srv.syncSessionPromptToGist(tc.id, tc.status, tc.endReason)
	}
	if attempts != 0 {
		t.Fatalf("expected no Gist sync for short, exactly-10-minute, incomplete, abandoned, or invalid sessions; got %d requests", attempts)
	}

	srv.syncSessionPromptToGist("sess_gf_solo", "completed", "finished")
	if attempts != 1 {
		t.Fatalf("expected completed solo session over 10 minutes to sync once, got %d requests", attempts)
	}
	if !srv.lastGistSyncStatus.Success {
		t.Fatalf("expected successful Gist sync after completed session over 10 minutes, got %+v", srv.lastGistSyncStatus)
	}
	srv.lastGistSyncStatus = gistSyncStatus{Trigger: "not_triggered"}
	srv.syncSessionPromptToGist("sess_gf_accompanied", "completed", "finished")
	if !srv.lastGistSyncStatus.Success || srv.lastGistSyncStatus.Trigger != "completed" {
		t.Fatalf("expected completed accompanied session over 10 minutes to enter Gist sync, got %+v", srv.lastGistSyncStatus)
	}
}

func TestNextDailyPromptSyncAtUsesTaipei2350(t *testing.T) {
	loc := time.FixedZone("Asia/Taipei", 8*3600)
	tests := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"before_daily_time", time.Date(2026, 12, 17, 23, 49, 0, 0, loc), time.Date(2026, 12, 17, 23, 50, 0, 0, loc)},
		{"at_daily_time", time.Date(2026, 12, 17, 23, 50, 0, 0, loc), time.Date(2026, 12, 18, 23, 50, 0, 0, loc)},
		{"utc_input", time.Date(2026, 12, 17, 15, 49, 0, 0, time.UTC), time.Date(2026, 12, 17, 23, 50, 0, 0, loc)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextDailyPromptSyncAt(tc.now); !got.Equal(tc.want) {
				t.Fatalf("nextDailyPromptSyncAt(%s) = %s, want %s", tc.now, got, tc.want)
			}
		})
	}
}

func TestDailyPromptSyncOnlyPushesWhenPromptChanges(t *testing.T) {
	srv := newTestServer(t, "1234")
	seedPromptVocabulary(t, srv, "story_daily_prompt", "河", "he2", "河流")

	promptBody := "daily prompt v1"
	srv.buildPromptPlanForSync = func(_ context.Context, childID string, _ *childStoryPlanInputs) (*childStoryPlanResult, error) {
		return &childStoryPlanResult{ChildID: childID, StoryGenerationPrompt: promptBody}, nil
	}
	attempts := 0
	mockGist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"aa8591c33578eb903d881cd133ec8fc3"}`))
	}))
	defer mockGist.Close()
	srv.gistAPIBaseURL = mockGist.URL
	t.Setenv("GITHUB_GIST_TOKEN", "test_token_daily")

	srv.syncDailyPromptIfUpdated()
	if attempts != 1 || !srv.lastGistSyncStatus.Success || srv.lastGistSyncStatus.Trigger != "daily_check" {
		t.Fatalf("expected first daily check to push prompt once, attempts=%d status=%+v", attempts, srv.lastGistSyncStatus)
	}
	srv.syncDailyPromptIfUpdated()
	if attempts != 1 || !srv.lastGistSyncStatus.Success || !srv.lastGistSyncStatus.Unchanged {
		t.Fatalf("expected unchanged daily prompt to avoid another PATCH, attempts=%d status=%+v", attempts, srv.lastGistSyncStatus)
	}

	srv.promptTemplateVersion = "test-template-v2"
	promptBody = "daily prompt v2"
	srv.syncDailyPromptIfUpdated()
	if attempts != 2 || !srv.lastGistSyncStatus.Success || srv.lastGistSyncStatus.Trigger != "daily_check" {
		t.Fatalf("expected changed daily prompt to push once, attempts=%d status=%+v", attempts, srv.lastGistSyncStatus)
	}
}

func TestChildAnimationViewsStoreDetailedPlaybackHistory(t *testing.T) {
	srv := newTestServer(t, "1234")
	seedTestStory(t, srv, "story_animation_history")
	if _, err := srv.db.Exec(`UPDATE stories SET animation_url = 'https://cdn.example/animation.mp4' WHERE id = 'story_animation_history'`); err != nil {
		t.Fatalf("set story animation: %v", err)
	}
	handler := srv.Routes()
	startedAt := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339Nano)
	body := `{"story_id":"story_animation_history","media_type":"video","started_at":"` + startedAt + `","watched_seconds":42,"completed":true}`
	post := httptest.NewRequest(http.MethodPost, "/api/v1/children/child_default_liuliu/animation-views", strings.NewReader(body))
	post.Header.Set("Content-Type", "application/json")
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, post)
	if postRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", postRec.Code, postRec.Body.String())
	}

	get := httptest.NewRequest(http.MethodGet, "/api/v1/children/child_default_liuliu/animation-views", nil)
	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, get)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", getRec.Code, getRec.Body.String())
	}
	var response struct {
		Views []struct {
			StoryID        string `json:"story_id"`
			StoryTitle     string `json:"story_title"`
			MediaType      string `json:"media_type"`
			StartedAt      string `json:"started_at"`
			EndedAt        string `json:"ended_at"`
			WatchedSeconds int    `json:"watched_seconds"`
			Completed      bool   `json:"completed"`
		} `json:"views"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode animation views: %v; body=%s", err, getRec.Body.String())
	}
	if len(response.Views) != 1 {
		t.Fatalf("expected one animation view, got %d: %s", len(response.Views), getRec.Body.String())
	}
	view := response.Views[0]
	if view.StoryID != "story_animation_history" || view.StoryTitle != "测试故事" || view.MediaType != "video" || view.WatchedSeconds != 42 || !view.Completed {
		t.Fatalf("unexpected detailed animation view: %+v", view)
	}
	if view.StartedAt == "" || view.EndedAt == "" {
		t.Fatalf("expected start and end timestamps in view: %+v", view)
	}
}

func TestVocabularyEndpointReturnsLastSeenAndPostHelpUnhelped(t *testing.T) {
	srv := newTestServer(t, "1234")
	handler := srv.Routes()
	now := time.Now().UTC()
	ts := func(hoursAgo float64) string {
		return now.Add(-time.Duration(hoursAgo * float64(time.Hour))).Format(time.RFC3339)
	}

	seedTestStory(t, srv, "story_v_align")
	_, _ = srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('ver_va', 'story_v_align', 1, '河', 'chk_va', 'published')`)
	_, _ = srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES ('sent_va', 'ver_va', 0, '河')`)
	_, _ = srv.db.Exec(`INSERT INTO sentence_tokens (id, sentence_id, token_index, character, pinyin, word, word_index) VALUES ('tok_va', 'sent_va', 0, '河', 'hé', '小河', 0)`)
	_, _ = srv.db.Exec(`INSERT INTO sentence_tokens (id, sentence_id, token_index, character, pinyin, word, word_index) VALUES ('tok_va_en', 'sent_va', 1, 'A', '', 'Apple', 1)`)
	_, _ = srv.db.Exec(`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status, pinyin_hint_enabled) VALUES ('sess_va', 'child_default_liuliu', 'ver_va', 'solo', 'completed', 0)`)

	_, _ = srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES ('sv_va_0', 'sess_va', 'sent_va', ?, 5000, 1)`, ts(72))
	for i := 0; i < 3; i++ {
		_, _ = srv.db.Exec(`INSERT INTO character_events (id, sentence_view_id, token_id, character, pinyin_played, clicked_at, is_valid) VALUES (?, 'sv_va_0', 'tok_va', '河', 'hé', ?, 1)`, "ce_va_"+string(rune('a'+i)), ts(72-0.01*float64(i+1)))
		_, _ = srv.db.Exec(`INSERT INTO character_events (id, sentence_view_id, token_id, character, pinyin_played, clicked_at, is_valid) VALUES (?, 'sv_va_0', 'tok_va_en', 'A', '', ?, 1)`, "ce_va_en_"+string(rune('a'+i)), ts(72-0.01*float64(i+1)))
	}
	for i, h := range []float64{48, 24, 1} {
		_, _ = srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES (?, 'sess_va', 'sent_va', ?, 5000, 1)`, "sv_va_ok_"+string(rune('a'+i)), ts(h))
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/children/child_default_liuliu/vocabulary", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Vocabulary []childVocabStat `json:"vocabulary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Vocabulary) != 1 {
		t.Fatalf("unexpected vocabulary response: %s", rec.Body.String())
	}
	got := resp.Vocabulary[0]
	if got.LastSeenAt == "" || got.PostHelpUnhelped != 3 || got.EstimatedStatus != "likely_familiar" {
		t.Fatalf("expected last_seen_at non-empty, post_help_unhelped=3, graduated likely_familiar; got %+v", got)
	}

	storiesReq := httptest.NewRequest(http.MethodGet, "/api/v1/stories?child_id=child_default_liuliu", nil)
	storiesRec := httptest.NewRecorder()
	handler.ServeHTTP(storiesRec, storiesReq)
	var storiesResp struct {
		Stories []struct {
			ReviewCharCount int `json:"review_char_count"`
		} `json:"stories"`
	}
	if err := json.Unmarshal(storiesRec.Body.Bytes(), &storiesResp); err != nil || len(storiesResp.Stories) != 1 {
		t.Fatalf("unexpected stories response: %s", storiesRec.Body.String())
	}
	if storiesResp.Stories[0].ReviewCharCount != 1 {
		t.Fatalf("expected English token to be excluded from review-character count, got %d", storiesResp.Stories[0].ReviewCharCount)
	}
}

func TestStoryListMarksPreviouslyCompletedStoriesAcrossVersions(t *testing.T) {
	srv := newTestServer(t, "1234")
	handler := srv.Routes()

	seedTestStory(t, srv, "story_history_completed")
	seedTestStory(t, srv, "story_history_in_progress")
	for _, version := range []struct {
		id        string
		storyID   string
		versionNo int
	}{{"history_completed_v1", "story_history_completed", 1}, {"history_completed_v2", "story_history_completed", 2}, {"history_progress_v1", "story_history_in_progress", 1}} {
		if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES (?, ?, ?, '测试。', ?, 'published')`, version.id, version.storyID, version.versionNo, "chk_"+version.id); err != nil {
			t.Fatalf("seed version %s: %v", version.id, err)
		}
	}
	if _, err := srv.db.Exec(`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status) VALUES ('history_completed_session', 'child_default_liuliu', 'history_completed_v1', 'solo', 'completed')`); err != nil {
		t.Fatalf("seed completed session: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status) VALUES ('history_active_session', 'child_default_liuliu', 'history_progress_v1', 'solo', 'active')`); err != nil {
		t.Fatalf("seed active session: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/stories?child_id=child_default_liuliu", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var response struct {
		Stories []struct {
			ID           string `json:"id"`
			HasCompleted bool   `json:"has_completed"`
		} `json:"stories"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode story list: %v; body=%s", err, rec.Body.String())
	}
	completed, inProgress := false, false
	for _, story := range response.Stories {
		switch story.ID {
		case "story_history_completed":
			completed = story.HasCompleted
		case "story_history_in_progress":
			inProgress = story.HasCompleted
		}
	}
	if !completed {
		t.Fatal("expected a completed older version to unlock the current story")
	}
	if inProgress {
		t.Fatal("an active, unfinished session must not unlock the story")
	}
}

func TestAdminGistPushPromptReturnsLatestPromptAndSyncsGist(t *testing.T) {
	srv := newTestServer(t, "1234")
	srv.gistSyncBackoff = time.Millisecond
	handler := srv.Routes()

	// 未带 PIN 必须拒绝
	reqUnauth := httptest.NewRequest(http.MethodPost, "/api/v1/admin/gist-push-prompt", strings.NewReader(`{"child_id":"child_default_liuliu"}`))
	recUnauth := httptest.NewRecorder()
	handler.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without PIN, got %d", recUnauth.Code)
	}

	var pushedContent string
	mockGist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if files, ok := body["files"].(map[string]any); ok {
			if np, ok := files["next_prompt.md"].(map[string]any); ok {
				if c, ok := np["content"].(string); ok {
					pushedContent = c
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"aa8591c33578eb903d881cd133ec8fc3"}`))
	}))
	defer mockGist.Close()

	srv.gistAPIBaseURL = mockGist.URL
	t.Setenv("GITHUB_GIST_TOKEN", "test_token_manual_push")

	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/gist-push-prompt", strings.NewReader(`{"child_id":"child_default_liuliu"}`))
	req.Header.Set("X-Guardian-Pin", "1234")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		StoryGenerationPrompt string         `json:"story_generation_prompt"`
		GistSync              gistSyncStatus `json:"gist_sync"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if strings.TrimSpace(resp.StoryGenerationPrompt) == "" {
		t.Fatalf("expected non-empty story_generation_prompt")
	}
	if !resp.GistSync.Success || resp.GistSync.Trigger != "manual_push" {
		t.Fatalf("expected gist_sync success with trigger=manual_push, got %+v", resp.GistSync)
	}
	if !strings.Contains(pushedContent, "trigger: manual_push") || strings.Contains(pushedContent, "child_name:") {
		t.Fatalf("unexpected pushed Gist content metadata: %s", pushedContent)
	}
}

func TestTTSAudioCandidatesRespectRequestedLanguage(t *testing.T) {
	english := ttsAudioCandidates("hello world", "en-US")
	if len(english) != 2 || !strings.Contains(english[0], "le=eng") || !strings.Contains(english[1], "lan=en") {
		t.Fatalf("expected English dictionary providers, got %v", english)
	}
	if normalizeTTSLanguage("EN-gb") != "en" {
		t.Fatalf("expected English language normalization, got %q", normalizeTTSLanguage("EN-gb"))
	}

	chinese := ttsAudioCandidates("你好", "zh-CN")
	if len(chinese) != 2 || !strings.Contains(chinese[0], "le=zh") || !strings.Contains(chinese[1], "lan=zh") {
		t.Fatalf("expected Chinese providers, got %v", chinese)
	}
	if normalizeTTSLanguage("") != "zh" {
		t.Fatalf("expected missing language to default to Chinese, got %q", normalizeTTSLanguage(""))
	}
}

func TestPatchChildProfilePreservesReadingAndRecognitionHistory(t *testing.T) {
	srv := newTestServer(t, "1234")
	seed := []string{
		`INSERT INTO stories (id, title, theme, description, cover_url, status) VALUES ('profile_story', '测试故事', '探索', '', '', 'published')`,
		`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum) VALUES ('profile_version', 'profile_story', 1, '学习记录测试', 'profile-checksum')`,
		`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES ('profile_sentence', 'profile_version', 0, '认识汉字。')`,
		`INSERT INTO sentence_tokens (id, sentence_id, token_index, character, pinyin, word, word_index) VALUES ('profile_token', 'profile_sentence', 0, '认', 'rèn', '认识', 0)`,
		`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status, current_sentence_index) VALUES ('profile_session', 'child_default_liuliu', 'profile_version', 'solo', 'completed', 1)`,
		`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, exited_at, dwell_time_ms) VALUES ('profile_view', 'profile_session', 'profile_sentence', '2026-12-01T10:00:00Z', '2026-12-01T10:01:00Z', 60000)`,
		`INSERT INTO character_events (id, sentence_view_id, token_id, character, pinyin_played) VALUES ('profile_event', 'profile_view', 'profile_token', '认', 'rèn')`,
	}
	for _, statement := range seed {
		if _, err := srv.db.Exec(statement); err != nil {
			t.Fatalf("seed profile history: %v", err)
		}
	}

	handler := srv.Routes()
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/children/child_default_liuliu", strings.NewReader(`{"name":"侯郡博","avatar":"minecraft-wither-storm"}`))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	var profile struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		Avatar        string `json:"avatar"`
		LearningStage string `json:"learning_stage"`
		CreatedAt     string `json:"created_at"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &profile); err != nil {
		t.Fatalf("decode profile response: %v", err)
	}
	if profile.ID != "child_default_liuliu" || profile.Name != "侯郡博" || profile.Avatar != "minecraft-wither-storm" {
		t.Fatalf("unexpected updated profile: %+v", profile)
	}
	if profile.LearningStage != "学龄前/一年级" {
		t.Fatalf("expected learning stage to remain unchanged, got %q", profile.LearningStage)
	}

	var sessionID, childID, eventID, character, pinyin string
	var sentenceIndex, sessionCount, eventCount int
	if err := srv.db.QueryRow(`
		SELECT rs.id, rs.child_id, rs.current_sentence_index, ce.id, ce.character, ce.pinyin_played
		FROM reading_sessions rs
		JOIN sentence_views sv ON sv.session_id = rs.id
		JOIN character_events ce ON ce.sentence_view_id = sv.id
		WHERE rs.id = 'profile_session'
	`).Scan(&sessionID, &childID, &sentenceIndex, &eventID, &character, &pinyin); err != nil {
		t.Fatalf("query preserved history: %v", err)
	}
	if sessionID != "profile_session" || childID != "child_default_liuliu" || sentenceIndex != 1 || eventID != "profile_event" || character != "认" || pinyin != "rèn" {
		t.Fatalf("reading or recognition history changed: session=%q child=%q index=%d event=%q character=%q pinyin=%q", sessionID, childID, sentenceIndex, eventID, character, pinyin)
	}
	if err := srv.db.QueryRow(`SELECT COUNT(*) FROM reading_sessions WHERE child_id = 'child_default_liuliu'`).Scan(&sessionCount); err != nil {
		t.Fatalf("count preserved sessions: %v", err)
	}
	if err := srv.db.QueryRow(`SELECT COUNT(*) FROM character_events ce JOIN sentence_views sv ON sv.id = ce.sentence_view_id JOIN reading_sessions rs ON rs.id = sv.session_id WHERE rs.child_id = 'child_default_liuliu'`).Scan(&eventCount); err != nil {
		t.Fatalf("count preserved recognition events: %v", err)
	}
	if sessionCount != 1 || eventCount != 1 {
		t.Fatalf("expected one preserved reading session and recognition event, got sessions=%d events=%d", sessionCount, eventCount)
	}
}

func TestIsYouTubeStoryAnimationURL(t *testing.T) {
	valid := []string{
		"https://www.youtube.com/embed/osUZ6MMekGM?start=236&end=947",
		"https://youtube.com/watch?v=osUZ6MMekGM&t=236",
		"https://youtu.be/osUZ6MMekGM?start=236",
		"https://www.youtube-nocookie.com/embed/osUZ6MMekGM",
	}
	for _, rawURL := range valid {
		if !isYouTubeStoryAnimationURL(rawURL) {
			t.Errorf("expected valid YouTube animation URL to be recognized: %q", rawURL)
		}
	}
	invalid := []string{
		"https://youtube.com.evil.example/embed/osUZ6MMekGM",
		"https://youtube.com/embed/not-a-valid-id",
		"https://cdn.example/video.mp4",
		"http://youtube.com/embed/osUZ6MMekGM",
		"https://youtu.be/",
	}
	for _, rawURL := range invalid {
		if isYouTubeStoryAnimationURL(rawURL) {
			t.Errorf("expected non-YouTube or invalid URL to be rejected: %q", rawURL)
		}
	}
}

func TestGistPullUpdatesAnimationForAlreadyImportedYouTubeStory(t *testing.T) {
	srv := newTestServer(t, "1234")
	markerPath := filepath.Join(srv.cfg.DataDir, config.MountMarkerFile)
	if err := os.WriteFile(markerPath, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write mount marker: %v", err)
	}
	const version = "20261206231630"
	const storyID = "story_animation_existing"
	const animationURL = "https://www.youtube.com/embed/osUZ6MMekGM?start=236&end=947"
	seedTestStory(t, srv, storyID)
	if _, err := srv.db.Exec(`UPDATE stories SET description = ? WHERE id = ?`, "[GistVersion:"+version+"]", storyID); err != nil {
		t.Fatalf("tag existing story: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('version_animation_existing', ?, 1, '测试故事。', 'animation-checksum', 'published')`, storyID); err != nil {
		t.Fatalf("seed story version: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES ('sentence_animation_existing', 'version_animation_existing', 0, '测试故事。')`); err != nil {
		t.Fatalf("seed story sentence: %v", err)
	}

	mockGist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"files": map[string]any{
				"next_story.json": map[string]any{
					"content": `{"version":"20261206231630","story_id":"story_animation_existing","title":"Boom Town 的侠盗","sentences":["测试故事。"],"animation_url":"https://www.youtube.com/embed/osUZ6MMekGM?start=236&end=947"}`,
				},
			},
		})
	}))
	defer mockGist.Close()
	srv.gistAPIBaseURL = mockGist.URL

	result, err := srv.pullAndImportStoryFromGist(context.Background(), false)
	if err != nil {
		t.Fatalf("pull existing Gist story: %v", err)
	}
	if result.Status != "already_imported" || result.AnimationURL != animationURL {
		t.Fatalf("expected existing story result to include YouTube animation URL, got %+v", result)
	}
	var storedURL string
	if err := srv.db.QueryRow(`SELECT animation_url FROM stories WHERE id = ?`, storyID).Scan(&storedURL); err != nil {
		t.Fatalf("query stored animation URL: %v", err)
	}
	if storedURL != animationURL {
		t.Fatalf("expected YouTube URL to be stored unchanged, got %q", storedURL)
	}
	if _, err := os.Stat(filepath.Join(srv.cfg.MediaDir(), "stories", storyID)); !os.IsNotExist(err) {
		t.Fatalf("expected YouTube animation URL to be stored without downloading media; stat error=%v", err)
	}
}

func TestPatchChildProfileValidatesFieldsAndUnknownChild(t *testing.T) {
	srv := newTestServer(t, "1234")
	handler := srv.Routes()
	for _, test := range []struct {
		path string
		body string
		want int
	}{
		{path: "/api/v1/children/child_default_liuliu", body: `{"name":"  ","avatar":"minecraft-jesse"}`, want: http.StatusBadRequest},
		{path: "/api/v1/children/child_default_liuliu", body: `{"name":"侯郡博","avatar":"custom-emoji"}`, want: http.StatusBadRequest},
		{path: "/api/v1/children/missing-child", body: `{"name":"侯郡博","avatar":"minecraft-jesse"}`, want: http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodPatch, test.path, strings.NewReader(test.body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != test.want {
			t.Errorf("PATCH %s: expected status %d, got %d: %s", test.path, test.want, rec.Code, rec.Body.String())
		}
	}
}

func TestComputeSessionReadingStatsSubtractsFullscreenImageTime(t *testing.T) {
	srv := newTestServer(t, "1234")
	seedTestStory(t, srv, "story_fullscreen_time")
	if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('version_fullscreen_time', 'story_fullscreen_time', 1, ?, 'fullscreen-checksum', 'published')`, strings.Repeat("读", 60)); err != nil {
		t.Fatalf("seed story version: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES ('sentence_fullscreen_time', 'version_fullscreen_time', 0, ?)`, strings.Repeat("读", 60)); err != nil {
		t.Fatalf("seed story sentence: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status) VALUES ('session_fullscreen_time', 'child_default_liuliu', 'version_fullscreen_time', 'solo', 'completed')`); err != nil {
		t.Fatalf("seed reading session: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES ('view_fullscreen_time', 'session_fullscreen_time', 'sentence_fullscreen_time', ?, 60000, 1)`, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatalf("seed sentence view: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO sentence_view_image_times (sentence_view_id, image_fullscreen_ms) VALUES ('view_fullscreen_time', 20000)`); err != nil {
		t.Fatalf("seed fullscreen time: %v", err)
	}

	effectiveMs, viewCount, effectiveSentenceCount := srv.computeSessionReadingStats(context.Background(), "session_fullscreen_time")
	if effectiveMs != 40000 || viewCount != 1 || effectiveSentenceCount != 1 {
		t.Fatalf("expected 40s effective reading across one effective page, got ms=%d views=%d pages=%d", effectiveMs, viewCount, effectiveSentenceCount)
	}
}

func TestAdminReadingConfirmationRequiresPinAndCanBeRevisedOrCleared(t *testing.T) {
	srv := newTestServer(t, "1234")
	seedTestStory(t, srv, "story_reading_confirmation")
	if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('version_reading_confirmation', 'story_reading_confirmation', 1, '测试文本', 'confirmation-checksum', 'published')`); err != nil {
		t.Fatalf("seed story version: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status) VALUES ('session_reading_confirmation', 'child_default_liuliu', 'version_reading_confirmation', 'solo', 'completed')`); err != nil {
		t.Fatalf("seed reading session: %v", err)
	}

	handler := srv.Routes()
	post := func(pin, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/sessions/session_reading_confirmation/reading-confirmation", strings.NewReader(body))
		req.Header.Set("X-Guardian-Pin", pin)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("0000", `{"is_actual_reading":true}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong PIN status = %d, want %d: %s", rec.Code, http.StatusUnauthorized, rec.Body.String())
	}
	if rec := post("1234", `{"is_actual_reading":true}`); rec.Code != http.StatusOK {
		t.Fatalf("confirm true status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var confirmed int
	if err := srv.db.QueryRow(`SELECT is_actual_reading FROM reading_session_reading_confirmations WHERE session_id = 'session_reading_confirmation'`).Scan(&confirmed); err != nil {
		t.Fatalf("query true confirmation: %v", err)
	}
	if confirmed != 1 {
		t.Fatalf("confirmed value = %d, want 1", confirmed)
	}
	if rec := post("1234", `{"is_actual_reading":false}`); rec.Code != http.StatusOK {
		t.Fatalf("revise false status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if err := srv.db.QueryRow(`SELECT is_actual_reading FROM reading_session_reading_confirmations WHERE session_id = 'session_reading_confirmation'`).Scan(&confirmed); err != nil {
		t.Fatalf("query revised confirmation: %v", err)
	}
	if confirmed != 0 {
		t.Fatalf("revised value = %d, want 0", confirmed)
	}
	if rec := post("1234", `{"is_actual_reading":null}`); rec.Code != http.StatusOK {
		t.Fatalf("clear confirmation status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var remaining int
	if err := srv.db.QueryRow(`SELECT COUNT(*) FROM reading_session_reading_confirmations WHERE session_id = 'session_reading_confirmation'`).Scan(&remaining); err != nil {
		t.Fatalf("query cleared confirmation: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("confirmation rows after clear = %d, want 0", remaining)
	}
}

func TestStoryVersionDetailReturnsProofreadStatus(t *testing.T) {
	srv := newTestServer(t, "1234")
	seedTestStory(t, srv, "story_proofread_status")
	if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('version_proofread_status', 'story_proofread_status', 1, '行。', 'proofread-checksum', 'published')`); err != nil {
		t.Fatalf("seed story version: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES ('sentence_proofread_status', 'version_proofread_status', 0, '行。')`); err != nil {
		t.Fatalf("seed story sentence: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO sentence_tokens (id, sentence_id, token_index, character, pinyin, word, word_index, is_polyphone, proofread_status) VALUES ('token_proofread_status', 'sentence_proofread_status', 0, '行', 'xíng', '行', 0, 1, 'pending')`); err != nil {
		t.Fatalf("seed pending token: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/stories/story_proofread_status/versions/version_proofread_status", nil)
	rec := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("story detail status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var response struct {
		Sentences []struct {
			Tokens []struct {
				ProofreadStatus string `json:"proofread_status"`
			} `json:"tokens"`
		} `json:"sentences"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode story detail response: %v", err)
	}
	if len(response.Sentences) != 1 || len(response.Sentences[0].Tokens) != 1 {
		t.Fatalf("story detail token structure = %+v, want one sentence with one token", response.Sentences)
	}
	if got := response.Sentences[0].Tokens[0].ProofreadStatus; got != "pending" {
		t.Fatalf("proofread_status = %q, want pending", got)
	}
}

func TestAdminPolyphoneProofreadListAndConfirmation(t *testing.T) {
	srv := newTestServer(t, "1234")
	seedTestStory(t, srv, "story_polyphone_queue")
	if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('version_polyphone_queue', 'story_polyphone_queue', 1, '行。', 'polyphone-queue-checksum', 'published')`); err != nil {
		t.Fatalf("seed story version: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES ('sentence_polyphone_queue', 'version_polyphone_queue', 0, '行。')`); err != nil {
		t.Fatalf("seed story sentence: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO sentence_tokens (id, sentence_id, token_index, character, pinyin, word, word_index, is_polyphone, proofread_status) VALUES ('token_polyphone_queue', 'sentence_polyphone_queue', 0, '行', 'xíng', '行', 0, 1, 'pending')`); err != nil {
		t.Fatalf("seed pending token: %v", err)
	}

	handler := srv.Routes()
	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/v1/admin/polyphones/pending", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("pending list without PIN status = %d, want %d", unauthorized.Code, http.StatusUnauthorized)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/polyphones/pending", nil)
	listReq.Header.Set("X-Guardian-Pin", "1234")
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("pending list status = %d, want %d: %s", listRec.Code, http.StatusOK, listRec.Body.String())
	}
	var listed struct {
		Items []pendingPolyphoneTokenDTO `json:"items"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode pending list: %v", err)
	}
	if len(listed.Items) != 1 || listed.Items[0].TokenID != "token_polyphone_queue" || listed.Items[0].SentenceText != "行。" || listed.Items[0].ProofreadStatus != "pending" {
		t.Fatalf("pending list items = %+v, want the one contextualized pending polyphone", listed.Items)
	}

	confirmReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/polyphones/confirm", bytes.NewBufferString(`{"token_id":"token_polyphone_queue","pinyin":"háng"}`))
	confirmReq.Header.Set("X-Guardian-Pin", "1234")
	confirmReq.Header.Set("Content-Type", "application/json")
	confirmRec := httptest.NewRecorder()
	handler.ServeHTTP(confirmRec, confirmReq)
	if confirmRec.Code != http.StatusOK {
		t.Fatalf("confirm status = %d, want %d: %s", confirmRec.Code, http.StatusOK, confirmRec.Body.String())
	}
	var savedPinyin, savedStatus string
	if err := srv.db.QueryRow(`SELECT pinyin, proofread_status FROM sentence_tokens WHERE id = 'token_polyphone_queue'`).Scan(&savedPinyin, &savedStatus); err != nil {
		t.Fatalf("query confirmed token: %v", err)
	}
	if savedPinyin != "háng" || savedStatus != "verified" {
		t.Fatalf("saved token = (%q, %q), want (háng, verified)", savedPinyin, savedStatus)
	}
}

func TestSessionCharacterTapTextsAreGroupedAndSortedByClickCount(t *testing.T) {
	srv := newTestServer(t, "1234")
	seedTestStory(t, srv, "story_tap_texts")
	if _, err := srv.db.Exec(`INSERT INTO story_versions (id, story_id, version_number, text_content, checksum, status) VALUES ('version_tap_texts', 'story_tap_texts', 1, '小河旁的森林', 'tap-text-checksum', 'published')`); err != nil {
		t.Fatalf("seed story version: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO story_sentences (id, version_id, sequence_index, text) VALUES ('sentence_tap_texts', 'version_tap_texts', 0, '小河旁的森林')`); err != nil {
		t.Fatalf("seed story sentence: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO reading_sessions (id, child_id, story_version_id, mode, status) VALUES ('session_tap_texts', 'child_default_liuliu', 'version_tap_texts', 'solo', 'completed')`); err != nil {
		t.Fatalf("seed reading session: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO sentence_views (id, session_id, sentence_id, entered_at, dwell_time_ms, is_valid) VALUES ('view_tap_texts', 'session_tap_texts', 'sentence_tap_texts', ?, 5000, 1)`, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatalf("seed sentence view: %v", err)
	}
	for _, token := range []struct {
		id, character, word string
		tokenIndex          int
	}{
		{id: "token_river_h", character: "河", word: "小河", tokenIndex: 0},
		{id: "token_river_x", character: "小", word: "小河", tokenIndex: 1},
		{id: "token_forest", character: "森", word: "森林", tokenIndex: 2},
	} {
		if _, err := srv.db.Exec(`INSERT INTO sentence_tokens (id, sentence_id, token_index, character, pinyin, word, word_index) VALUES (?, 'sentence_tap_texts', ?, ?, 'x', ?, 0)`, token.id, token.tokenIndex, token.character, token.word); err != nil {
			t.Fatalf("seed token %s: %v", token.id, err)
		}
	}
	insertEvent := func(id, tokenID, character string, valid int) {
		t.Helper()
		if _, err := srv.db.Exec(`INSERT INTO character_events (id, sentence_view_id, token_id, character, pinyin_played, is_valid) VALUES (?, 'view_tap_texts', ?, ?, 'x', ?)`, id, tokenID, character, valid); err != nil {
			t.Fatalf("seed character event %s: %v", id, err)
		}
	}
	insertEvent("event_river_1", "token_river_h", "河", 1)
	insertEvent("event_river_2", "token_river_h", "河", 1)
	insertEvent("event_river_3", "token_river_x", "小", 1)
	insertEvent("event_forest_1", "token_forest", "森", 1)
	insertEvent("event_forest_2", "token_forest", "森", 1)
	insertEvent("event_forest_3", "token_forest", "森", 1)
	insertEvent("event_forest_4", "token_forest", "森", 1)
	insertEvent("event_forest_5", "token_forest", "森", 0)

	got := srv.sessionCharacterTapTexts(context.Background(), "session_tap_texts")
	if len(got) != 3 {
		t.Fatalf("query text entries = %d, want 3: %+v", len(got), got)
	}
	if got[0].Text != "森" || got[0].Count != 4 {
		t.Fatalf("first query text = %+v, want 森 with 4 clicks", got[0])
	}
	if got[1].Text != "河" || got[1].Count != 2 {
		t.Fatalf("second query text = %+v, want 河 with 2 clicks", got[1])
	}
	if got[2].Text != "小" || got[2].Count != 1 {
		t.Fatalf("third query text = %+v, want 小 with 1 click", got[2])
	}
}
