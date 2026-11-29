package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/2erTwo6/mebot/internal/onebot"
)

// downloadIncomingFiles fetches private chat files before ingestion so the
// agents see a real local path instead of just a file name. Group files are
// left as placeholders: they are not needed by the group model.
func (a *App) downloadIncomingFiles(ctx context.Context, p *onebot.Parsed) {
	for _, ref := range p.Files {
		if ref.PartIndex < 0 || ref.PartIndex >= len(p.Parts) {
			continue
		}
		part := &p.Parts[ref.PartIndex]
		if ref.URL == "" {
			part.Text = fmt.Sprintf("[文件: %s（没有下载地址）]", ref.Name)
			continue
		}
		if ref.Size > a.cfg.Agent.MaxDownloadBytes {
			part.Text = fmt.Sprintf("[文件: %s（%d 字节，超过上限 %d，未下载）]", ref.Name, ref.Size, a.cfg.Agent.MaxDownloadBytes)
			continue
		}
		dir := filepath.Join(a.cfg.DataDir, "files", uuid.NewString())
		path, size, err := downloadTo(ctx, dir, ref.Name, ref.URL, a.cfg.Agent.MaxDownloadBytes)
		if err != nil {
			a.log.Warn("download incoming file", "name", ref.Name, "err", err)
			part.Text = fmt.Sprintf("[文件: %s（下载失败）]", ref.Name)
			continue
		}
		part.FilePath = path
		part.FileSize = size
		part.Text = fmt.Sprintf("[文件: %s，本地路径: %s]", ref.Name, path)
	}
}

func downloadTo(ctx context.Context, dir, name, url string, maxBytes int64) (string, int64, error) {
	name = filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	if name == "" || name == "." || name == "/" {
		name = "file"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", 0, err
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("http %s", resp.Status)
	}
	dest := filepath.Join(dir, name)
	f, err := os.Create(dest)
	if err != nil {
		return "", 0, err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dest)
		return "", 0, err
	}
	if n > maxBytes {
		_ = os.Remove(dest)
		return "", 0, fmt.Errorf("file larger than %d bytes", maxBytes)
	}
	return dest, n, nil
}
