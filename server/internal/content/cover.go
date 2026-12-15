package content

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SaveStoryCoverImage writes an independent cover asset beside a story version's
// body illustrations and returns its Reader media URL.
func SaveStoryCoverImage(mediaDir, storyID, versionID, ext string, image []byte) (string, error) {
	if len(image) == 0 {
		return "", fmt.Errorf("story cover image is empty")
	}
	if strings.TrimSpace(mediaDir) == "" {
		return "", fmt.Errorf("story media directory is empty")
	}
	if err := ValidateSafeIdentifier("story_id", storyID); err != nil {
		return "", err
	}
	if err := ValidateSafeIdentifier("version_id", versionID); err != nil {
		return "", err
	}

	ext = strings.ToLower(strings.TrimSpace(ext))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif":
	default:
		return "", fmt.Errorf("unsupported story cover image extension %q", ext)
	}

	mediaRoot := filepath.Clean(mediaDir)
	versionDir := filepath.Join(mediaRoot, "stories", storyID, versionID)
	rel, err := filepath.Rel(mediaRoot, versionDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("story cover path traversal blocked: %s", versionDir)
	}
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		return "", fmt.Errorf("create story cover directory: %w", err)
	}

	file, err := os.CreateTemp(versionDir, ".cover-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temporary story cover: %w", err)
	}
	tmpPath := file.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if _, err := file.Write(image); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("write story cover: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("sync story cover: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("close story cover: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return "", fmt.Errorf("set story cover permissions: %w", err)
	}

	filename := "cover" + ext
	if err := os.Rename(tmpPath, filepath.Join(versionDir, filename)); err != nil {
		return "", fmt.Errorf("install story cover: %w", err)
	}
	return fmt.Sprintf("/media/stories/%s/%s/%s", storyID, versionID, filename), nil
}
