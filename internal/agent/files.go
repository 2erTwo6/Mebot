package agent

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxListEntries = 200
	maxTreeEntries = 300
	maxCatBytes    = 64 << 10
)

func (m *Manager) resolvePath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return m.cfg.Agent.Workspace, nil
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[2:])
		}
	}
	return filepath.Abs(path)
}

func (m *Manager) listDir(path string) (string, error) {
	abs, err := m.resolvePath(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return fmt.Sprintf("%s\t%s\t%s", filepath.Base(abs), humanSize(info.Size()), info.ModTime().Format("2006-01-02 15:04")), nil
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "(空目录)", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s:\n", abs)
	for i, e := range entries {
		if i >= maxListEntries {
			fmt.Fprintf(&b, "... 还有 %d 项未显示\n", len(entries)-i)
			break
		}
		info, ierr := e.Info()
		if ierr != nil {
			fmt.Fprintf(&b, "%s\t?\n", e.Name())
			continue
		}
		if e.IsDir() {
			fmt.Fprintf(&b, "%s/\t-\t%s\n", e.Name(), info.ModTime().Format("2006-01-02 15:04"))
		} else {
			fmt.Fprintf(&b, "%s\t%s\t%s\n", e.Name(), humanSize(info.Size()), info.ModTime().Format("2006-01-02 15:04"))
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (m *Manager) tree(path string, depth int) (string, error) {
	abs, err := m.resolvePath(path)
	if err != nil {
		return "", err
	}
	if depth <= 0 {
		depth = 2
	}
	if depth > 6 {
		depth = 6
	}
	var b strings.Builder
	count := 0
	var walk func(dir, prefix string, level int)
	walk = func(dir, prefix string, level int) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			fmt.Fprintf(&b, "%s[无法读取: %v]\n", prefix, err)
			return
		}
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].IsDir() != entries[j].IsDir() {
				return entries[i].IsDir()
			}
			return entries[i].Name() < entries[j].Name()
		})
		for _, e := range entries {
			if count >= maxTreeEntries {
				fmt.Fprintf(&b, "%s...\n", prefix)
				return
			}
			count++
			if e.IsDir() {
				fmt.Fprintf(&b, "%s%s/\n", prefix, e.Name())
				if level < depth {
					walk(filepath.Join(dir, e.Name()), prefix+"  ", level+1)
				}
				continue
			}
			info, ierr := e.Info()
			if ierr != nil {
				fmt.Fprintf(&b, "%s%s\n", prefix, e.Name())
			} else {
				fmt.Fprintf(&b, "%s%s (%s)\n", prefix, e.Name(), humanSize(info.Size()))
			}
		}
	}
	walk(abs, "", 1)
	if b.Len() == 0 {
		return "(空目录)", nil
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func (m *Manager) catFile(path string) (string, error) {
	abs, err := m.resolvePath(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("是目录，不是文件")
	}
	f, err := os.Open(abs)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, maxCatBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return "", err
	}
	data := buf[:n]
	if i := bytes.IndexByte(data, 0); i >= 0 {
		return "", fmt.Errorf("二进制文件，拒绝读取")
	}
	out := string(data)
	if int64(n) < info.Size() {
		out += fmt.Sprintf("\n[已截断：只读取前 %d 字节，文件共 %d 字节]", n, info.Size())
	}
	return out, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}
