package guard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/Se7enbrc/shale/internal/controller"
	"github.com/Se7enbrc/shale/internal/detect"
)

// State represents the current lifecycle state of the guarded inference service.
type State string

const (
	StateIdle     State = "idle"
	StateHeld     State = "held"
	StateCooldown State = "cooldown"
)

// Hold represents an active reason keeping inference paused.
type Hold struct {
	Reason    string    `json:"reason"`
	Source    string    `json:"source"` // "api", "nvml", "d3d"
	Detail    string    `json:"detail,omitempty"`
	Acquired  time.Time `json:"acquired_at"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// Snapshot is a JSON-serializable view of the guard state.
type Snapshot struct {
	State             State                  `json:"state"`
	TargetRunning     bool                   `json:"target_running"`
	Holds             []Hold                 `json:"holds"`
	CooldownEndsAt    *time.Time             `json:"cooldown_ends_at,omitempty"`
	CooldownRemaining string                 `json:"cooldown_remaining,omitempty"`
	LastGPUProcesses  []detect.GPUProcess    `json:"last_gpu_processes,omitempty"`
	UpdatedAt         time.Time              `json:"updated_at"`
}

// Config configures the Guard state machine.
type Config struct {
	Cooldown     time.Duration
	PollInterval time.Duration
	Logger       *slog.Logger
	Now          func() time.Time
}

// Guard coordinates holds from Sunshine/CLI and local GPU/D3D detectors,
// cleanly stopping and restarting the target inference controller.
type Guard struct {
	ctrl     controller.Controller
	detector detect.Detector
	cfg      Config
	log      *slog.Logger
	now      func() time.Time

	mu            sync.Mutex
	state         State
	targetRunning bool
	holds         map[string]Hold
	cooldownEnd   time.Time
	lastProcs     []detect.GPUProcess
	updatedAt     time.Time
}

// New creates a new Guard.
func New(ctrl controller.Controller, det detect.Detector, cfg Config) *Guard {
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 60 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 5 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	return &Guard{
		ctrl:          ctrl,
		detector:      det,
		cfg:           cfg,
		log:           cfg.Logger,
		now:           cfg.Now,
		state:         StateIdle,
		targetRunning: true,
		holds:         make(map[string]Hold),
		updatedAt:     cfg.Now(),
	}
}

// Hold acquires or refreshes a named hold and immediately stops the target if running.
func (g *Guard) Hold(ctx context.Context, reason, source, detail string, ttl time.Duration) (Snapshot, error) {
	if reason == "" {
		return Snapshot{}, errors.New("hold reason is required")
	}
	if source == "" {
		source = "api"
	}

	g.mu.Lock()
	now := g.now()
	h := Hold{
		Reason:   reason,
		Source:   source,
		Detail:   detail,
		Acquired: now,
	}
	if existing, ok := g.holds[reason]; ok {
		h.Acquired = existing.Acquired
	}
	if ttl > 0 {
		h.ExpiresAt = now.Add(ttl)
	}
	g.holds[reason] = h
	g.cooldownEnd = time.Time{}

	needStop := g.state != StateHeld || g.targetRunning
	prevState := g.state
	g.state = StateHeld
	g.updatedAt = now
	g.mu.Unlock()

	if needStop {
		g.log.Info("pausing inference", "reason", reason, "source", source, "detail", detail, "prev_state", prevState)
		if err := g.ctrl.Stop(ctx); err != nil {
			g.log.Error("failed to stop target", "error", err)
			return g.Snapshot(), fmt.Errorf("stop target: %w", err)
		}
		g.mu.Lock()
		g.targetRunning = false
		g.updatedAt = g.now()
		g.mu.Unlock()
	}

	return g.Snapshot(), nil
}

// Release removes a named hold. If no holds remain, transitions to Cooldown.
func (g *Guard) Release(reason string) Snapshot {
	g.mu.Lock()
	defer g.mu.Unlock()

	if _, ok := g.holds[reason]; !ok {
		return g.snapshotLocked()
	}

	delete(g.holds, reason)
	now := g.now()
	g.updatedAt = now
	g.log.Info("released hold", "reason", reason, "remaining_holds", len(g.holds))

	if len(g.holds) == 0 && g.state == StateHeld {
		g.state = StateCooldown
		g.cooldownEnd = now.Add(g.cfg.Cooldown)
		g.log.Info("all holds released, entering cooldown", "cooldown", g.cfg.Cooldown)
	}

	return g.snapshotLocked()
}

// Tick evaluates expired holds, polls the local GPU/D3D detector, and restarts
// the target once cooldown expires.
func (g *Guard) Tick(ctx context.Context) error {
	now := g.now()

	// 1. Expire any TTL holds.
	g.mu.Lock()
	for reason, h := range g.holds {
		if !h.ExpiresAt.IsZero() && !now.Before(h.ExpiresAt) {
			g.log.Info("hold expired", "reason", reason)
			delete(g.holds, reason)
		}
	}
	if len(g.holds) == 0 && g.state == StateHeld {
		g.state = StateCooldown
		g.cooldownEnd = now.Add(g.cfg.Cooldown)
		g.updatedAt = now
		g.log.Info("holds cleared after expiry, entering cooldown", "cooldown", g.cfg.Cooldown)
	}
	g.mu.Unlock()

	// 2. Poll local GPU / D3D detector if configured.
	if g.detector != nil {
		res, err := g.detector.Check(ctx)
		if err != nil {
			g.log.Warn("detector check failed", "error", err)
		} else {
			g.mu.Lock()
			g.lastProcs = res.Processes
			g.mu.Unlock()

			if res.NVMLActive {
				if _, err := g.Hold(ctx, "nvml", "nvml", res.NVMLDetail, 0); err != nil {
					return err
				}
			} else {
				g.Release("nvml")
			}

			if res.D3DFullscreen {
				if _, err := g.Hold(ctx, "d3d", "d3d", "QUNS_RUNNING_D3D_FULL_SCREEN", 0); err != nil {
					return err
				}
			} else {
				g.Release("d3d")
			}
		}
	}

	// 3. Check whether cooldown has elapsed.
	g.mu.Lock()
	shouldStart := g.state == StateCooldown && len(g.holds) == 0 && !g.cooldownEnd.IsZero() && !g.now().Before(g.cooldownEnd)
	g.mu.Unlock()

	if shouldStart {
		g.log.Info("cooldown elapsed, resuming inference")
		if err := g.ctrl.Start(ctx); err != nil {
			g.log.Error("failed to start target", "error", err)
			return fmt.Errorf("start target: %w", err)
		}
		g.mu.Lock()
		// Only transition to idle if no new hold arrived while Start was running.
		if len(g.holds) == 0 {
			g.state = StateIdle
			g.targetRunning = true
			g.cooldownEnd = time.Time{}
			g.updatedAt = g.now()
		}
		g.mu.Unlock()
	}

	return nil
}

// Run starts the background polling loop until ctx is canceled.
func (g *Guard) Run(ctx context.Context) error {
	// Sync initial running state from controller if available.
	if running, err := g.ctrl.IsRunning(ctx); err == nil {
		g.mu.Lock()
		g.targetRunning = running
		g.mu.Unlock()
	}

	ticker := time.NewTicker(g.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := g.Tick(ctx); err != nil {
				g.log.Warn("guard tick error", "error", err)
			}
		}
	}
}

// Snapshot returns the current guard state.
func (g *Guard) Snapshot() Snapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.snapshotLocked()
}

func (g *Guard) snapshotLocked() Snapshot {
	holds := make([]Hold, 0, len(g.holds))
	for _, h := range g.holds {
		holds = append(holds, h)
	}
	sort.Slice(holds, func(i, j int) bool {
		return holds[i].Reason < holds[j].Reason
	})

	snap := Snapshot{
		State:            g.state,
		TargetRunning:    g.targetRunning,
		Holds:            holds,
		LastGPUProcesses: append([]detect.GPUProcess(nil), g.lastProcs...),
		UpdatedAt:        g.updatedAt,
	}
	if g.state == StateCooldown && !g.cooldownEnd.IsZero() {
		end := g.cooldownEnd
		snap.CooldownEndsAt = &end
		rem := end.Sub(g.now())
		if rem < 0 {
			rem = 0
		}
		snap.CooldownRemaining = rem.Round(time.Second).String()
	}
	return snap
}

// Handler returns an http.Handler exposing /status, /hold, and /release.
func (g *Guard) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, g.Snapshot())
	})
	mux.HandleFunc("POST /hold", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Reason string `json:"reason"`
			Detail string `json:"detail"`
			TTL    string `json:"ttl"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json body"})
			return
		}
		var ttl time.Duration
		if req.TTL != "" {
			d, err := time.ParseDuration(req.TTL)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid ttl duration"})
				return
			}
			ttl = d
		}
		snap, err := g.Hold(r.Context(), req.Reason, "api", req.Detail, ttl)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "snapshot": snap})
			return
		}
		writeJSON(w, http.StatusOK, snap)
	})
	mux.HandleFunc("POST /release", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Reason string `json:"reason"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Reason == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "reason is required"})
			return
		}
		snap := g.Release(req.Reason)
		writeJSON(w, http.StatusOK, snap)
	})
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
