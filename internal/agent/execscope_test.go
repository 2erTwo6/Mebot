package agent

import (
	"log/slog"
	"os"
	"reflect"
	"testing"
)

// TestMain pins the scope factory to the plain fallback: package tests must not
// create transient systemd units on the host running them.
func TestMain(m *testing.M) {
	newBashScopeFunc = func(*slog.Logger, int64) *bashScope { return &bashScope{} }
	os.Exit(m.Run())
}

func TestBashScopeArgsWithMemoryCap(t *testing.T) {
	s := &bashScope{systemdRun: "systemd-run", systemctl: "systemctl"}
	got := s.scopeArgs("mebot-bash-1-1", []string{"/bin/bash", "-lc", "echo hi"}, 2<<30)
	want := []string{
		"--scope", "--quiet", "--collect",
		"--property=MemoryMax=2147483648",
		"--property=MemorySwapMax=0",
		"--unit=mebot-bash-1-1", "--",
		"/bin/bash", "-lc", "echo hi",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scopeArgs = %#v, want %#v", got, want)
	}
}

func TestBashScopeArgsWithoutCap(t *testing.T) {
	s := &bashScope{systemdRun: "systemd-run", systemctl: "systemctl"}
	got := s.scopeArgs("u", []string{"/bin/true"}, 0)
	for _, arg := range got {
		if len(arg) > len("--property=") && arg[:len("--property=")] == "--property=" {
			t.Fatalf("uncapped scope must not pass properties, got %#v", got)
		}
	}
}

func TestBashScopeArgsUserMode(t *testing.T) {
	s := &bashScope{systemdRun: "systemd-run", systemctl: "systemctl", user: true}
	got := s.scopeArgs("u", []string{"/bin/true"}, 0)
	if len(got) == 0 || got[0] != "--scope" {
		t.Fatalf("user scope args = %#v, want --scope first", got)
	}
	found := false
	for _, arg := range got {
		if arg == "--user" {
			found = true
		}
	}
	if !found {
		t.Fatalf("user scope args = %#v, want --user", got)
	}
}

func TestBashScopeCommandFallback(t *testing.T) {
	got := (&bashScope{}).command("echo hi", 1<<30)
	if got.unit != "" {
		t.Fatalf("fallback command must have no unit, got %q", got.unit)
	}
	want := []string{"/bin/bash", "-lc", "echo hi"}
	if !reflect.DeepEqual(got.argv, want) {
		t.Fatalf("fallback argv = %#v, want %#v", got.argv, want)
	}
}

func TestBashScopeCommandWrapsWhenEnabled(t *testing.T) {
	s := &bashScope{systemdRun: "/usr/bin/systemd-run", systemctl: "/usr/bin/systemctl"}
	first := s.command("echo hi", 1<<30)
	second := s.command("echo hi", 1<<30)
	if first.unit == "" || first.unit == second.unit {
		t.Fatalf("units must be non-empty and unique, got %q and %q", first.unit, second.unit)
	}
	if first.argv[0] != "/usr/bin/systemd-run" {
		t.Fatalf("argv[0] = %q, want systemd-run", first.argv[0])
	}
}

func TestBashScopeKillWithoutUnitIsNoop(t *testing.T) {
	s := &bashScope{systemdRun: "systemd-run", systemctl: "systemctl"}
	s.kill("")
	(&bashScope{}).kill("mebot-bash-1-1")
}

func TestResolveBashMemoryMax(t *testing.T) {
	if got := resolveBashMemoryMax(-1); got != 0 {
		t.Fatalf("disabled cap = %d, want 0", got)
	}
	if got := resolveBashMemoryMax(1 << 30); got != 1<<30 {
		t.Fatalf("explicit cap = %d, want 1 GiB", got)
	}
	total := physicalMemory()
	want := int64(0)
	if total > 0 {
		want = total / 100 * autoMemoryPercent
	}
	if got := resolveBashMemoryMax(0); got != want {
		t.Fatalf("automatic cap = %d, want %d (physicalMemory=%d)", got, want, total)
	}
}
