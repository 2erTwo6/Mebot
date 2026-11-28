package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestDownloadTo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hello file"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	path, n, err := downloadTo(context.Background(), dir, "a.txt", srv.URL, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len("hello file")) {
		t.Fatalf("size = %d", n)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "hello file" {
		t.Fatalf("data=%q err=%v", data, err)
	}
}

func TestDownloadToRejectsOversize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 100)))
	}))
	defer srv.Close()
	if _, _, err := downloadTo(context.Background(), t.TempDir(), "big.bin", srv.URL, 10); err == nil {
		t.Fatal("expected oversize error")
	}
}
