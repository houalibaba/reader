package content

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestSaveStoryCoverImageUsesDedicatedFile(t *testing.T) {
	mediaDir := t.TempDir()
	image := []byte("independent cover bytes")

	mediaURL, err := SaveStoryCoverImage(mediaDir, "story_cover_test", "story_cover_test_v1", ".png", image)
	if err != nil {
		t.Fatalf("save story cover: %v", err)
	}
	wantURL := "/media/stories/story_cover_test/story_cover_test_v1/cover.png"
	if mediaURL != wantURL {
		t.Fatalf("media URL = %q, want %q", mediaURL, wantURL)
	}

	coverPath := filepath.Join(mediaDir, "stories", "story_cover_test", "story_cover_test_v1", "cover.png")
	stored, err := os.ReadFile(coverPath)
	if err != nil {
		t.Fatalf("read saved cover: %v", err)
	}
	if !bytes.Equal(stored, image) {
		t.Fatalf("saved cover bytes differ: got %q, want %q", stored, image)
	}

	bodyPath := filepath.Join(mediaDir, "stories", "story_cover_test", "story_cover_test_v1", "custom_00.png")
	if _, err := os.Stat(bodyPath); !os.IsNotExist(err) {
		t.Fatalf("independent cover write unexpectedly created or replaced a body illustration: stat error=%v", err)
	}
}

func TestSaveStoryCoverImageRejectsUnsafeInputs(t *testing.T) {
	mediaDir := t.TempDir()
	for _, test := range []struct {
		name      string
		storyID   string
		versionID string
		ext       string
		image     []byte
	}{
		{name: "unsafe story id", storyID: "../escape", versionID: "v1", ext: ".png", image: []byte("x")},
		{name: "unsafe version id", storyID: "story_safe", versionID: "../escape", ext: ".png", image: []byte("x")},
		{name: "unsupported extension", storyID: "story_safe", versionID: "v1", ext: ".svg", image: []byte("x")},
		{name: "empty image", storyID: "story_safe", versionID: "v1", ext: ".png"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := SaveStoryCoverImage(mediaDir, test.storyID, test.versionID, test.ext, test.image); err == nil {
				t.Fatal("expected unsafe cover input to be rejected")
			}
		})
	}
}
