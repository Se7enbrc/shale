package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Se7enbrc/shale/internal/controller"
	"github.com/Se7enbrc/shale/internal/detect"
	"github.com/Se7enbrc/shale/internal/guard"
)

var (
	version = "dev"
	commit  = "none"
)

const defaultAddr = "127.0.0.1:9472"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "daemon":
		err = runDaemon(os.Args[2:])
	case "hold":
		err = runHold(os.Args[2:])
	case "release":
		err = runRelease(os.Args[2:])
	case "status":
		err = runStatus(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Printf("shale %s (%s)\n", version, commit)
		return
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "shale: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `shale - Lightweight Windows GPU guard for local LLM inference

Usage:
  shale daemon  [flags]   Run the background GPU/D3D watcher and HTTP control server
  shale hold    [flags]   Acquire a named hold and pause inference immediately
  shale release [flags]   Release a named hold (starts cooldown if no holds remain)
  shale status  [flags]   Print current guard state and active holds
  shale version           Print build version`)
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	addr := fs.String("addr", defaultAddr, "HTTP listen address")
	taskName := fs.String("task", "BasaltServer", "Windows Scheduled Task name to pause/resume")
	procName := fs.String("process", "basalt.exe", "Optional process image name to force-stop alongside the task")
	stopCmd := fs.String("stop-cmd", "", "Custom stop command (overrides --task)")
	startCmd := fs.String("start-cmd", "", "Custom start command (overrides --task)")
	cooldown := fs.Duration("cooldown", 60*time.Second, "Cooldown before restarting inference after all holds clear")
	poll := fs.Duration("poll", 5*time.Second, "GPU/D3D poll interval")
	vramMiB := fs.Uint64("vram-mb", 256, "VRAM threshold (MiB) for non-allowlisted GPU processes")
	ignoreCSV := fs.String("ignore", "", "Comma-separated extra process names to ignore (e.g. blender.exe,davinci.exe)")
	enableNVML := fs.Bool("nvml", true, "Enable NVML GPU process watcher")
	enableD3D := fs.Bool("d3d", true, "Enable Windows D3D fullscreen watcher")
	_ = fs.Parse(args)

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	var ctrl controller.Controller
	if *stopCmd != "" || *startCmd != "" {
		if *stopCmd == "" || *startCmd == "" {
			return errors.New("both --stop-cmd and --start-cmd must be set together")
		}
		ctrl = &controller.CommandController{StopCmd: *stopCmd, StartCmd: *startCmd}
	} else {
		ctrl = &controller.TaskController{TaskName: *taskName, ProcessName: *procName, Log: log}
	}

	var extraIgnore []string
	if *ignoreCSV != "" {
		for _, item := range strings.Split(*ignoreCSV, ",") {
			if s := strings.TrimSpace(item); s != "" {
				extraIgnore = append(extraIgnore, s)
			}
		}
	}

	det := detect.New(detect.Options{
		VRAMThresholdMiB: *vramMiB,
		IgnoreProcesses:  extraIgnore,
		EnableNVML:       *enableNVML,
		EnableD3D:        *enableD3D,
	}, log)

	g := guard.New(ctrl, det, guard.Config{
		Cooldown:     *cooldown,
		PollInterval: *poll,
		Logger:       log,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:              *addr,
		Handler:           g.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("shale daemon listening", "addr", *addr, "task", *taskName, "cooldown", cooldown.String(), "nvml", *enableNVML, "d3d", *enableD3D)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	go func() {
		_ = g.Run(ctx)
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down shale daemon")
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	}
}

func runHold(args []string) error {
	fs := flag.NewFlagSet("hold", flag.ExitOnError)
	addr := fs.String("addr", defaultAddr, "Shale daemon address")
	reason := fs.String("reason", "manual", "Hold reason name (e.g. sunshine, manual)")
	detail := fs.String("detail", "", "Optional hold detail")
	ttl := fs.String("ttl", "", "Optional TTL duration (e.g. 4h)")
	_ = fs.Parse(args)

	body, _ := json.Marshal(map[string]string{
		"reason": *reason,
		"detail": *detail,
		"ttl":    *ttl,
	})
	return callDaemon("POST", "http://"+*addr+"/hold", body)
}

func runRelease(args []string) error {
	fs := flag.NewFlagSet("release", flag.ExitOnError)
	addr := fs.String("addr", defaultAddr, "Shale daemon address")
	reason := fs.String("reason", "manual", "Hold reason name to release")
	_ = fs.Parse(args)

	body, _ := json.Marshal(map[string]string{"reason": *reason})
	return callDaemon("POST", "http://"+*addr+"/release", body)
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	addr := fs.String("addr", defaultAddr, "Shale daemon address")
	_ = fs.Parse(args)

	return callDaemon("GET", "http://"+*addr+"/status", nil)
}

func callDaemon(method, url string, body []byte) error {
	client := &http.Client{Timeout: 15 * time.Second}
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("contact daemon at %s: %w", url, err)
	}
	defer resp.Body.Close()

	out, _ := io.ReadAll(resp.Body)
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, out, "", "  "); err == nil {
		fmt.Println(pretty.String())
	} else {
		fmt.Println(string(out))
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("daemon returned HTTP %d", resp.StatusCode)
	}
	return nil
}
