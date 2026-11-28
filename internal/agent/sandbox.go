package agent

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/google/uuid"
)

// sandboxBash runs a command in a systemd mount-namespace sandbox whose root
// filesystem is read-only. Networking stays enabled on purpose: the frontdesk
// may read remote state with curl, it just cannot write local files.
//
// The sandbox relies on systemd-run, which exists on the target host and works
// because Mebot runs as root there.
func sandboxBash(ctx context.Context, command string, timeout time.Duration, maxOut int) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", errors.New("command is required")
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return "", errors.New("当前系统没有 systemd-run，无法启用只读沙箱")
	}
	unit := "mebot-fd-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	args := []string{
		"--pipe", "--wait", "--collect", "--quiet",
		"--unit=" + unit,
		"-p", "ProtectSystem=strict",
		"-p", "ProtectHome=read-only",
		"-p", "PrivateTmp=yes",
		"-p", "NoNewPrivileges=yes",
		"-p", "ProtectKernelTunables=yes",
		"-p", "ProtectControlGroups=yes",
		"-p", "RestrictSUIDSGID=yes",
		"-p", fmt.Sprintf("RuntimeMaxSec=%d", int(timeout.Seconds())),
		"-p", "KillMode=control-group",
		"/bin/bash", "-lc", command,
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "systemd-run", args...)
	buf := &cappedBuffer{max: maxOut}
	cmd.Stdout = buf
	cmd.Stderr = buf
	// A blocked child can keep the inherited stdout pipe open after
	// systemd-run itself is killed. Bound that wait so /stop can return
	// promptly even if the transient unit is slow to disappear.
	cmd.WaitDelay = 2 * time.Second

	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-runCtx.Done():
			// Killing systemd-run does not stop the transient unit. The unit
			// may not exist yet, so retry the stop briefly.
			for i := 0; i < 20; i++ {
				_ = exec.Command("systemctl", "stop", "--no-block", unit+".service").Run()
				_ = exec.Command("systemctl", "kill", "--signal=KILL", unit+".service").Run()
				select {
				case <-finished:
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		case <-finished:
		}
	}()

	err := cmd.Run()
	out := strings.TrimSpace(buf.String())
	if buf.truncated {
		out += "\n[输出已截断]"
	}
	if runCtx.Err() != nil {
		// Cover the race where cancellation happens just as the command exits.
		_ = exec.Command("systemctl", "stop", "--no-block", unit+".service").Run()
		_ = exec.Command("systemctl", "kill", "--signal=KILL", unit+".service").Run()
		return out, errors.New("命令超时")
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && out != "" {
			return out, fmt.Errorf("exit status %d", exitErr.ExitCode())
		}
		return out, err
	}
	if out == "" {
		return "(无输出)", nil
	}
	return out, nil
}
