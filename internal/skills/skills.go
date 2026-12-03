// Package skills owns the on-disk skill library: it materializes the built-in
// skills beside the active config and discovers user-authored ones while a
// worker task is being assembled. A skill is a folder holding SKILL.md whose
// frontmatter carries a name and a description; the body is loaded on demand by
// the worker, never up front.
package skills

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// DirName is the folder that holds skills, created beside the config file.
const DirName = "skills"

//go:embed assets
var assets embed.FS

// Skill is one discovered skill. Path is relative to the skills directory, for
// example "my-skill/SKILL.md".
type Skill struct {
	Name        string
	Description string
	Path        string
}

// Dir returns the skills directory that belongs to a config directory.
func Dir(configDir string) string {
	if configDir == "" {
		configDir = "."
	}
	return filepath.Join(configDir, DirName)
}

// Ensure creates the skills directory and writes every built-in skill whose
// file is missing. Existing files are never overwritten, so local edits (and
// deletions of a built-in, which reappear on the next start) behave predictably.
// It returns the skills directory.
func Ensure(configDir string) (string, error) {
	dir := Dir(configDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create skills directory: %w", err)
	}
	err := fs.WalkDir(assets, "assets", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != "SKILL.md" {
			return nil
		}
		rel := strings.TrimPrefix(name, "assets/")
		target := filepath.Join(dir, filepath.FromSlash(rel))
		if _, statErr := os.Stat(target); statErr == nil {
			return nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("stat skill %s: %w", target, statErr)
		}
		body, readErr := assets.ReadFile(name)
		if readErr != nil {
			return fmt.Errorf("read embedded skill %s: %w", name, readErr)
		}
		if mkErr := os.MkdirAll(filepath.Dir(target), 0o755); mkErr != nil {
			return fmt.Errorf("create skill directory for %s: %w", target, mkErr)
		}
		// O_EXCL keeps a concurrently created file intact.
		f, openErr := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if openErr != nil {
			if errors.Is(openErr, os.ErrExist) {
				return nil
			}
			return fmt.Errorf("write skill %s: %w", target, openErr)
		}
		if _, writeErr := f.Write(body); writeErr != nil {
			_ = f.Close()
			return fmt.Errorf("write skill %s: %w", target, writeErr)
		}
		if closeErr := f.Close(); closeErr != nil {
			return fmt.Errorf("close skill %s: %w", target, closeErr)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return dir, nil
}

// Discover lists the readable skills under dir, sorted by name. A missing
// directory is empty rather than an error; a malformed SKILL.md is skipped so
// one broken skill cannot hide the others.
func Discover(dir string) ([]Skill, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read skills directory: %w", err)
	}
	var found []Skill
	for _, entry := range entries {
		if entry.IsDir() {
			rel := path.Join(entry.Name(), "SKILL.md")
			skill, ok := parseSkill(filepath.Join(dir, filepath.FromSlash(rel)), rel, entry.Name())
			if ok {
				found = append(found, skill)
			}
			continue
		}
		ext := filepath.Ext(entry.Name())
		if !strings.EqualFold(ext, ".md") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ext)
		skill, ok := parseSkill(filepath.Join(dir, entry.Name()), entry.Name(), name)
		if ok {
			found = append(found, skill)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Name < found[j].Name })
	return found, nil
}

// Block renders the <skills> section of the worker prompt. It returns "" when
// there is nothing to list.
func Block(dir string, list []Skill) string {
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<skills>\n")
	b.WriteString("下面是本机可用的技能。每个技能是一组按需加载的任务指令：需要时先用 bash 读取对应的 SKILL.md 全文，再按其中的步骤执行，不要只凭描述推断做法。\n")
	b.WriteString("技能目录：" + dir + "\n")
	for _, skill := range list {
		fmt.Fprintf(&b, "- `%s`：%s（文件：%s）\n", skill.Name, skill.Description, skill.Path)
	}
	b.WriteString("</skills>")
	return b.String()
}

// parseSkill reads one SKILL.md and returns its name and description. fallback
// is the directory or file name used when the frontmatter omits a name. A file
// without frontmatter or without a description is treated as not a skill.
func parseSkill(file, rel, fallback string) (Skill, bool) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return Skill{}, false
	}
	fields, ok := parseFrontmatter(string(raw))
	if !ok {
		return Skill{}, false
	}
	description := strings.TrimSpace(fields["description"])
	if description == "" {
		return Skill{}, false
	}
	name := strings.TrimSpace(fields["name"])
	if name == "" {
		name = fallback
	}
	if name == "" {
		return Skill{}, false
	}
	return Skill{Name: name, Description: description, Path: rel}, true
}

// parseFrontmatter reads the simple "key: value" pairs between the leading
// "---" lines. It intentionally supports only single-line scalars: the format
// this project documents for skills.
func parseFrontmatter(raw string) (map[string]string, bool) {
	raw = strings.TrimPrefix(raw, "\ufeff")
	lines := strings.Split(raw, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return nil, false
	}
	fields := make(map[string]string)
	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		if line == "---" {
			return fields, true
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)
		fields[key] = value
	}
	return nil, false
}
