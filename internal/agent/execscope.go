package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Worker bash commands run inside their own transient systemd scope, the same
// confinement DeepSeek Harness applies to every subprocess it spawns. Without
// it a command that allocates more memory than the machine has OOMs inside
// mebot.service's cgroup; systemd counts that as a service failure and restarts
// the whole bot, interrupting every task it was running. Inside a scope the
// command gets its own cgroup, an optional memory cap enforced by the kernel,
// and one unit to kill on timeout — so a runaway command costs exactly one
// tool call, and the error comes back to the worker instead of a restart.
const (
	scopeProbeTimeout = 5 * time.Second
	scopeKillTimeout  = 5 * time.Second
	scopeUnitPrefix   = "mebot-bash"
	// scopeProbeMemory is the cap used by the startup probe. /bin/true needs a
	// page or two, so 64 MiB proves systemd accepted the property without
	// putting any pressure on the host.
	scopeProbeMemory = 64 << 20
	// autoMemoryPercent is the share of physical memory one command may take
	// when agent.bash_memory_max is left at its automatic default.
	autoMemoryPercent = 60
)

// bashScope is the systemd containment for worker commands. A zero value (or
// one whose probe failed) runs commands the old way, as plain children of the
// Mebot process.
type bashScope struct {
	// systemdRun is the resolved systemd-run path; empty means no scope.
	systemdRun string
	systemctl  string
	// user selects the user manager, for Mebot running as a normal user
	// rather than the root system service.
	user bool
	seq  atomic.Uint64
}

// bashExec is one resolved worker command: the argv to spawn plus the scope
// unit that owns it. unit is empty when the command runs without a scope.
type bashExec struct {
	argv []string
	unit string
}

// newBashScopeFunc is a test seam; production always probes the host once.
var newBashScopeFunc = newBashScope

func (s *bashScope) enabled() bool { return s != nil && s.systemdRun != "" }

// nextUnit returns a unique transient unit name. Mebot's PID separates
// restarts, the sequence separates commands within one process.
func (s *bashScope) nextUnit() string {
	return fmt.Sprintf("%s-%d-%d", scopeUnitPrefix, os.Getpid(), s.seq.Add(1))
}

// scopeArgs renders the systemd-run arguments for one unit. memMax <= 0 leaves
// the scope uncapped; a positive value caps both anonymous memory and swap so
// an allocation bomb hits the memcg OOM killer instead of thrashing zram.
func (s *bashScope) scopeArgs(unit string, argv []string, memMax int64) []string {
	args := []string{"--scope", "--quiet", "--collect"}
	if s.user {
		args = append(args, "--user")
	}
	if memMax > 0 {
		args = append(args,
			"--property=MemoryMax="+strconv.FormatInt(memMax, 10),
			"--property=MemorySwapMax=0")
	}
	args = append(args, "--unit="+unit, "--")
	return append(args, argv...)
}

// command resolves the spawn for one worker command.
func (s *bashScope) command(command string, memMax int64) bashExec {
	argv := []string{"/bin/bash", "-lc", command}
	if !s.enabled() {
		return bashExec{argv: argv}
	}
	unit := s.nextUnit()
	return bashExec{argv: append([]string{s.systemdRun}, s.scopeArgs(unit, argv, memMax)...), unit: unit}
}

// kill terminates every process in the unit's scope. It is a no-op when the
// command never got a unit (probe failed, or non-Linux host).
func (s *bashScope) kill(unit string) {
	if unit == "" || s.systemctl == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), scopeKillTimeout)
	defer cancel()
	args := []string{"kill", "--kill-whom=all", "--signal=SIGKILL", unit + ".scope"}
	if s.user {
		args = append([]string{"--user"}, args...)
	}
	_ = exec.CommandContext(ctx, s.systemctl, args...).Run()
}

// newBashScope probes whether this host can create transient scopes with a
// memory cap. A failure is not fatal: the bot keeps working with plain child
// processes, which is exactly the behaviour that let one command restart the
// whole service, so it is reported once at startup.
func newBashScope(log *slog.Logger, memMax int64) *bashScope {
	s := &bashScope{user: os.Geteuid() != 0}
	if runtime.GOOS != "linux" {
		log.Info("worker bash 不隔离：只有 Linux 支持 systemd scope")
		return s
	}
	runPath, err := exec.LookPath("systemd-run")
	if err != nil {
		log.Warn("worker bash 不隔离：找不到 systemd-run，命令会跑在 mebot 的 cgroup 内")
		return s
	}
	ctlPath, err := exec.LookPath("systemctl")
	if err != nil {
		log.Warn("worker bash 不隔离：找不到 systemctl", "err", err)
		return s
	}
	s.systemdRun, s.systemctl = runPath, ctlPath
	unit := s.nextUnit()
	ctx, cancel := context.WithTimeout(context.Background(), scopeProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, runPath, s.scopeArgs(unit, []string{"/bin/true"}, scopeProbeMemory)...).CombinedOutput()
	if err != nil {
		s.kill(unit)
		log.Warn("worker bash 不隔离：无法创建带内存上限的 systemd scope，命令会跑在 mebot 的 cgroup 内",
			"err", err, "output", strings.TrimSpace(string(out)))
		s.systemdRun, s.systemctl = "", ""
		return s
	}
	if memMax > 0 {
		log.Info("worker bash 使用独立 systemd scope", "memory_max", memMax)
	} else {
		log.Info("worker bash 使用独立 systemd scope（命令无内存上限）")
	}
	return s
}

// resolveBashMemoryMax applies agent.bash_memory_max: a positive value is the
// cap in bytes, zero asks for automatic sizing, and a negative value disables
// the cap.
func resolveBashMemoryMax(configured int64) int64 {
	switch {
	case configured > 0:
		return configured
	case configured < 0:
		return 0
	}
	total := physicalMemory()
	if total <= 0 {
		return 0
	}
	return total / 100 * autoMemoryPercent
}

// physicalMemory reports MemTotal in bytes, or 0 when it cannot be read.
func physicalMemory() int64 {
	if runtime.GOOS != "linux" {
		return 0
	}
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return kb * 1024
	}
	return 0
}
