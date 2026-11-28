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
	err := cmd.Run()
	out := strings.TrimSpace(buf.String())
	if buf.truncated {
		out += "\n[输出已截断]"
	}
	if runCtx.Err() != nil {
		// Killing systemd-run does not stop the transient unit.
		stop := exec.Command("systemctl", "stop", unit+".service")
		_ = stop.Run()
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
