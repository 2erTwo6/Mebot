package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureWritesBuiltinsAndKeepsEdits(t *testing.T) {
	dir, err := Ensure(t.TempDir())
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if filepath.Base(dir) != DirName {
		t.Fatalf("dir = %q, want a %q folder", dir, DirName)
	}
	for _, name := range []string{"skills-help", "mebot-mods"} {
		raw, err := os.ReadFile(filepath.Join(dir, name, "SKILL.md"))
		if err != nil {
			t.Fatalf("read built-in %s: %v", name, err)
		}
		body := string(raw)
		if !strings.Contains(body, "name: "+name) {
			t.Fatalf("%s frontmatter missing name: %q", name, body[:min(len(body), 80)])
		}
		if !strings.Contains(body, "description: ") {
			t.Fatalf("%s frontmatter missing description", name)
		}
	}

	edited := "---\nname: mebot-mods\ndescription: 本地改过\n---\n\n自定义正文\n"
	editedPath := filepath.Join(dir, "mebot-mods", "SKILL.md")
	if err := os.WriteFile(editedPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(filepath.Dir(dir)); err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	raw, err := os.ReadFile(editedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != edited {
		t.Fatalf("Ensure overwrote a local edit: %q", string(raw))
	}
}

func TestDiscoverFindsBundlesAndFlatFiles(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "zeta", "SKILL.md"),
		"---\nname: zeta\ndescription: 目录形式的技能\n---\n\n正文\n")
	writeFile(t, filepath.Join(root, "alpha.md"),
		"---\nname: alpha\ndescription: 单文件技能\n---\n\n正文\n")
	writeFile(t, filepath.Join(root, "fallback", "SKILL.md"),
		"---\ndescription: 没有写名字，用目录名\n---\n\n正文\n")
	writeFile(t, filepath.Join(root, "broken", "SKILL.md"), "没有 frontmatter\n")
	writeFile(t, filepath.Join(root, "nodesc", "SKILL.md"), "---\nname: nodesc\n---\n\n正文\n")
	writeFile(t, filepath.Join(root, "notes.txt"), "不是技能\n")

	list, err := Discover(root)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	got := make([]string, 0, len(list))
	for _, skill := range list {
		got = append(got, skill.Name)
	}
	want := []string{"alpha", "fallback", "zeta"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("names = %v, want %v", got, want)
	}
	if list[0].Path != "alpha.md" || list[2].Path != "zeta/SKILL.md" {
		t.Fatalf("unexpected paths: %#v", list)
	}
	if list[1].Description != "没有写名字，用目录名" {
		t.Fatalf("fallback description = %q", list[1].Description)
	}
}

func TestBlockListsSkillsAndOmitsEmpty(t *testing.T) {
	if block := Block("/x/skills", nil); block != "" {
		t.Fatalf("empty list rendered %q", block)
	}
	block := Block("/x/skills", []Skill{
		{Name: "alpha", Description: "做甲事时用", Path: "alpha/SKILL.md"},
		{Name: "beta", Description: "做乙事时用", Path: "beta.md"},
	})
	for _, want := range []string{
		"<skills>", "</skills>", "技能目录：/x/skills",
		"- `alpha`：做甲事时用（文件：alpha/SKILL.md）",
		"- `beta`：做乙事时用（文件：beta.md）",
		"读取对应的 SKILL.md 全文",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("block missing %q: %q", want, block)
		}
	}
}
