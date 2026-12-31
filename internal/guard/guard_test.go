package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Se7enbrc/shale/internal/detect"
)

type fakeController struct {
	mu      sync.Mutex
	running bool
	stops   int
	starts  int
}

func (f *fakeController) Stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = false
	f.stops++
	return nil
}

func (f *fakeController) Start(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = true
	f.starts++
	return nil
}

func (f *fakeController) IsRunning(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running, nil
}

type fakeDetector struct {
	mu  sync.Mutex
	res detect.Result
}

func (d *fakeDetector) Check(context.Context) (detect.Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.res, nil
}

func TestHoldReleaseCooldownLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC)
	ctrl := &fakeController{running: true}
	det := &fakeDetector{}
	g := New(ctrl, det, Config{
		Cooldown: 60 * time.Second,
		Now:      func() time.Time { return now },
	})

	ctx := context.Background()

	// Sunshine takes hold -> stops target immediately.
	snap, err := g.Hold(ctx, "sunshine", "api", "stream started", 0)
	if err != nil {
		t.Fatalf("Hold error: %v", err)
	}
	if snap.State != StateHeld || snap.TargetRunning {
		t.Fatalf("expected held & stopped, got %+v", snap)
	}
	if ctrl.stops != 1 {
		t.Fatalf("expected 1 stop, got %d", ctrl.stops)
	}

	// NVML also sees a game -> refcounted, does NOT double-stop.
	det.res = detect.Result{NVMLActive: true, NVMLDetail: "game.exe (4096 MiB)"}
	if err := g.Tick(ctx); err != nil {
		t.Fatalf("Tick error: %v", err)
	}
	if len(g.Snapshot().Holds) != 2 || ctrl.stops != 1 {
		t.Fatalf("expected 2 holds and 1 stop, got holds=%d stops=%d", len(g.Snapshot().Holds), ctrl.stops)
	}

	// Sunshine releases, but game is still using VRAM -> stays HELD.
	snap = g.Release("sunshine")
	if snap.State != StateHeld {
		t.Fatalf("expected still held while nvml active, got %s", snap.State)
	}

	// Game exits -> enters COOLDOWN.
	det.res = detect.Result{}
	if err := g.Tick(ctx); err != nil {
		t.Fatalf("Tick error: %v", err)
	}
	if g.Snapshot().State != StateCooldown {
		t.Fatalf("expected cooldown, got %s", g.Snapshot().State)
	}

	// Advance 30s -> still in cooldown, target still stopped.
	now = now.Add(30 * time.Second)
	if err := g.Tick(ctx); err != nil {
		t.Fatalf("Tick error: %v", err)
	}
	if ctrl.starts != 0 || g.Snapshot().State != StateCooldown {
		t.Fatalf("expected still cooling down at 30s, starts=%d state=%s", ctrl.starts, g.Snapshot().State)
	}

	// Another game launches during cooldown -> cancels cooldown without restarting.
	if _, err := g.Hold(ctx, "sunshine", "api", "second game", 0); err != nil {
		t.Fatalf("Hold error: %v", err)
	}
	if g.Snapshot().State != StateHeld || ctrl.starts != 0 {
		t.Fatalf("expected back to held with 0 starts, got state=%s starts=%d", g.Snapshot().State, ctrl.starts)
	}

	// Release and wait full 60s cooldown -> target starts cleanly.
	g.Release("sunshine")
	now = now.Add(61 * time.Second)
	if err := g.Tick(ctx); err != nil {
		t.Fatalf("Tick error: %v", err)
	}
	snap = g.Snapshot()
	if snap.State != StateIdle || !snap.TargetRunning || ctrl.starts != 1 {
		t.Fatalf("expected idle & started, got snap=%+v starts=%d", snap, ctrl.starts)
	}
}

func TestHTTPAPI(t *testing.T) {
	ctrl := &fakeController{running: true}
	g := New(ctrl, nil, Config{Cooldown: 30 * time.Second})
	h := g.Handler()

	// Hold via HTTP.
	req := httptest.NewRequest(http.MethodPost, "/hold", bytes.NewBufferString(`{"reason":"sunshine","detail":"glimmer"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var snap Snapshot
	if err := json.NewDecoder(rec.Body).Decode(&snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.State != StateHeld || len(snap.Holds) != 1 {
		t.Fatalf("unexpected snap: %+v", snap)
	}

	// Release via HTTP.
	req2 := httptest.NewRequest(http.MethodPost, "/release", bytes.NewBufferString(`{"reason":"sunshine"}`))
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec2.Code)
	}
	var snap2 Snapshot
	if err := json.NewDecoder(rec2.Body).Decode(&snap2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap2.State != StateCooldown {
		t.Fatalf("expected cooldown, got %s", snap2.State)
	}
}
