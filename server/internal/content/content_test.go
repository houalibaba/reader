package content

import (
	"bytes"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
)

func intPtr(v int) *int { return &v }

func TestSaveUserPreparedImagesEvenDistributionAndSparseIndex(t *testing.T) {
	mediaDir := t.TempDir()

	img1 := base64.StdEncoding.EncodeToString([]byte("image-payload-chapter-1"))
	img2 := base64.StdEncoding.EncodeToString([]byte("image-payload-chapter-2"))
	img3 := base64.StdEncoding.EncodeToString([]byte("image-payload-chapter-3"))
	img4 := base64.StdEncoding.EncodeToString([]byte("image-payload-chapter-4"))

	// 1. 4 unindexed chapter images distributed evenly across 8 sentences (2 lines per image)
	urls, err := SaveUserPreparedImages(mediaDir, "story_even", "story_even_v1", []CustomImageUpload{
		{Filename: "ch1.png", DataBase64: img1},
		{Filename: "ch2.png", DataBase64: img2},
		{Filename: "ch3.png", DataBase64: img3},
		{Filename: "ch4.png", DataBase64: img4},
	}, 8)
	if err != nil {
		t.Fatalf("SaveUserPreparedImages even failed: %v", err)
	}
	if len(urls) != 8 {
		t.Fatalf("expected 8 urls, got %d", len(urls))
	}
	if urls[0] != urls[1] || urls[2] != urls[3] || urls[4] != urls[5] || urls[6] != urls[7] {
		t.Fatalf("expected pairs of sentences to share chapter images: %v", urls)
	}
	if urls[0] == urls[2] || urls[2] == urls[4] || urls[4] == urls[6] {
		t.Fatalf("expected distinct chapter images across chapters: %v", urls)
	}

	// 2. Manual sparse per-sentence bindings (e.g. only sentence 1 and sentence 4 out of 6)
	sparseURLs, err := SaveUserPreparedImages(mediaDir, "story_sparse", "story_sparse_v1", []CustomImageUpload{
		{SentenceIndex: intPtr(1), Filename: "s02.png", DataBase64: img1},
		{SentenceIndex: intPtr(4), Filename: "s05.png", DataBase64: img2},
	}, 6)
	if err != nil {
		t.Fatalf("SaveUserPreparedImages sparse failed: %v", err)
	}
	if len(sparseURLs) != 6 {
		t.Fatalf("expected 6 urls, got %d", len(sparseURLs))
	}
	if sparseURLs[1] == "" || sparseURLs[4] == "" || sparseURLs[1] == sparseURLs[4] {
		t.Fatalf("expected distinct non-empty URLs at indices 1 and 4, got %v", sparseURLs)
	}
	for _, emptyIdx := range []int{0, 2, 3, 5} {
		if sparseURLs[emptyIdx] != "" {
			t.Fatalf("expected index %d to remain empty in sparse binding, got %q", emptyIdx, sparseURLs[emptyIdx])
		}
	}

	// 3. Full SHA-256 deduplication must NOT collide two different images that share the same length and 64-byte prefix
	sharedPrefix := bytes.Repeat([]byte("A"), 128)
	collisionCandA := base64.StdEncoding.EncodeToString(append(append([]byte{}, sharedPrefix...), []byte("DIFF_TAIL_1")...))
	collisionCandB := base64.StdEncoding.EncodeToString(append(append([]byte{}, sharedPrefix...), []byte("DIFF_TAIL_2")...))

	noCollideURLs, err := SaveUserPreparedImages(mediaDir, "story_sha", "story_sha_v1", []CustomImageUpload{
		{Filename: "a.png", DataBase64: collisionCandA},
		{Filename: "b.png", DataBase64: collisionCandB},
	}, 2)
	if err != nil {
		t.Fatalf("SaveUserPreparedImages sha256 failed: %v", err)
	}
	if noCollideURLs[0] == noCollideURLs[1] {
		t.Fatalf("false-positive deduplication collision: %v", noCollideURLs)
	}

	// 4. Reject unsafe path traversal story_id / version_id
	if _, err := SaveUserPreparedImages(mediaDir, "../escape", "v1", []CustomImageUpload{{Filename: "a.png", DataBase64: img1}}, 1); err == nil {
		t.Fatal("expected path traversal story_id to be rejected")
	}
	if _, err := SaveUserPreparedImages(mediaDir, filepath.Join("a", "b"), "v1", []CustomImageUpload{{Filename: "a.png", DataBase64: img1}}, 1); err == nil {
		t.Fatal("expected slash in story_id to be rejected")
	}
	if err := ValidateSafeIdentifier("story_id", "story_valid-01"); err != nil {
		t.Fatalf("expected valid identifier to pass, got %v", err)
	}
	if err := ValidateSafeIdentifier("story_id", strings.Repeat("a", 100)); err == nil {
		t.Fatal("expected overly long identifier to be rejected")
	}
}

func TestValidateManifestAllowsWhitespaceSeparatorTokens(t *testing.T) {
	manifest := &StoryManifest{
		StoryID:       "story_english_spaces",
		Title:         "English spaces",
		VersionID:     "story_english_spaces_v1",
		VersionNumber: 1,
		Sentences: []SentenceManifest{{
			ID:     "sentence_english_spaces",
			Text:   "Hello world.",
			Tokens: SegmentAndAnnotate("sentence_english_spaces", "Hello world."),
		}},
	}

	if err := ValidateManifest(manifest); err != nil {
		t.Fatalf("expected whitespace separator tokens to be accepted: %v", err)
	}

	manifest.Sentences[0].Tokens[0].Character = ""
	if err := ValidateManifest(manifest); err == nil {
		t.Fatal("expected a truly empty character token to be rejected")
	}
}

func TestSegmentAndAnnotateSetsProofreadStatusForContextualAndFallbackPolyphones(t *testing.T) {
	tests := []struct {
		name       string
		text       string
		tokenIdx   int
		wantPinyin string
		wantWord   string
		wantPoly   bool
		wantStatus string
	}{
		{name: "unmatched single polyphone is pending", text: "行", tokenIdx: 0, wantPinyin: "xíng", wantWord: "行", wantPoly: true, wantStatus: "pending"},
		{name: "bank context is verified", text: "银行", tokenIdx: 1, wantPinyin: "háng", wantWord: "银行", wantPoly: true, wantStatus: "verified"},
		{name: "particle context is verified", text: "看着", tokenIdx: 1, wantPinyin: "zhe", wantWord: "看着", wantPoly: true, wantStatus: "verified"},
		{name: "着急 context is verified", text: "着急", tokenIdx: 0, wantPinyin: "zháo", wantWord: "着急", wantPoly: true, wantStatus: "verified"},
		{name: "land context is verified", text: "土地", tokenIdx: 1, wantPinyin: "dì", wantWord: "土地", wantPoly: true, wantStatus: "verified"},
		{name: "unambiguous single-character fallback stays verified", text: "熊", tokenIdx: 0, wantPinyin: "xióng", wantWord: "熊", wantPoly: false, wantStatus: "verified"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tokens := SegmentAndAnnotate("polyphone_test", tc.text)
			if tc.tokenIdx >= len(tokens) {
				t.Fatalf("token index %d out of range for %q", tc.tokenIdx, tc.text)
			}
			got := tokens[tc.tokenIdx]
			if got.Pinyin != tc.wantPinyin || got.Word != tc.wantWord || got.IsPolyphone != tc.wantPoly || got.ProofreadStatus != tc.wantStatus {
				t.Fatalf("token = (pinyin=%q, word=%q, poly=%t, proofread_status=%q), want (%q, %q, %t, %q)", got.Pinyin, got.Word, got.IsPolyphone, got.ProofreadStatus, tc.wantPinyin, tc.wantWord, tc.wantPoly, tc.wantStatus)
			}
		})
	}
}
