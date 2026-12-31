package controller

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"runtime"
	"strings"
)

// Controller starts, stops, and checks the status of the guarded inference service.
type Controller interface {
	Stop(ctx context.Context) error
	Start(ctx context.Context) error
	IsRunning(ctx context.Context) (bool, error)
}

// TaskController manages a Windows Scheduled Task (e.g. BasaltServer) and optionally
// cleans up any lingering child process by name when stopping.
type TaskController struct {
	TaskName    string
	ProcessName string // optional fallback image name (e.g. "basalt.exe") to terminate if Stop-ScheduledTask leaves children
	Log         *slog.Logger
}

func (t *TaskController) Stop(ctx context.Context) error {
	if runtime.GOOS != "windows" {
		t.log().Info("non-windows dry-run stop", "task", t.TaskName)
		return nil
	}
	ps := fmt.Sprintf("Stop-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue", psQuote(t.TaskName))
	if t.ProcessName != "" {
		ps += fmt.Sprintf("; Get-Process -Name %s -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue", psQuote(strings.TrimSuffix(t.ProcessName, ".exe")))
	}
	out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps).CombinedOutput()
	if err != nil {
		return fmt.Errorf("stop task %q: %w (%s)", t.TaskName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (t *TaskController) Start(ctx context.Context) error {
	if runtime.GOOS != "windows" {
		t.log().Info("non-windows dry-run start", "task", t.TaskName)
		return nil
	}
	ps := fmt.Sprintf("Start-ScheduledTask -TaskName %s", psQuote(t.TaskName))
	out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps).CombinedOutput()
	if err != nil {
		return fmt.Errorf("start task %q: %w (%s)", t.TaskName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (t *TaskController) IsRunning(ctx context.Context) (bool, error) {
	if runtime.GOOS != "windows" {
		return true, nil
	}
	ps := fmt.Sprintf("(Get-ScheduledTask -TaskName %s -ErrorAction Stop).State", psQuote(t.TaskName))
	out, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", ps).CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("query task %q: %w (%s)", t.TaskName, err, strings.TrimSpace(string(out)))
	}
	return strings.EqualFold(strings.TrimSpace(string(out)), "Running"), nil
}

func (t *TaskController) log() *slog.Logger {
	if t.Log != nil {
		return t.Log
	}
	return slog.Default()
}

// CommandController runs arbitrary stop/start shell commands.
type CommandController struct {
	StopCmd  string
	StartCmd string
}

func (c *CommandController) Stop(ctx context.Context) error {
	return runShell(ctx, c.StopCmd)
}

func (c *CommandController) Start(ctx context.Context) error {
	return runShell(ctx, c.StartCmd)
}

func (c *CommandController) IsRunning(context.Context) (bool, error) {
	return true, nil
}

func runShell(ctx context.Context, command string) error {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", command)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", command)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("command failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
