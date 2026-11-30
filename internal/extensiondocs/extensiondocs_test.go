package extensiondocs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureExtractsGuideOnce(t *testing.T) {
	dir := t.TempDir()
	path, err := Ensure(dir)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, FileName) {
		t.Fatalf("path = %q", path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "Mebot 扩展开发指南") {
		t.Fatalf("embedded guide looks wrong: %q", string(body[:80]))
	}

	const custom = "custom local guide"
	if err := os.WriteFile(path, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(dir); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != custom {
		t.Fatalf("Ensure overwrote an existing guide: %q", body)
	}
}
