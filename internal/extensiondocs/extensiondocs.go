// Package extensiondocs owns the extension-development guide that is shipped
// inside the Mebot binary and materialized beside the active config file.
package extensiondocs

import (
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const FileName = "mebot-extension-skills.md"

//go:embed mebot-extension-skills.md
var files embed.FS

// Ensure writes the embedded extension-development guide into dir when it is
// missing. Existing files are never overwritten, so local edits survive
// upgrades. It returns the absolute-ish path that the frontdesk should put in
// worker task instructions.
func Ensure(dir string) (string, error) {
	if dir == "" {
		dir = "."
	}
	path := filepath.Join(dir, FileName)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat extension skills guide: %w", err)
	}
	body, err := files.ReadFile(FileName)
	if err != nil {
		return "", fmt.Errorf("read embedded extension skills guide: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create extension skills directory: %w", err)
	}
	// O_EXCL avoids clobbering a file created concurrently by another process.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return path, nil
		}
		return "", fmt.Errorf("write extension skills guide: %w", err)
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("write extension skills guide: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("close extension skills guide: %w", err)
	}
	return path, nil
}
