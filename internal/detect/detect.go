package detect

import "context"

// GPUProcess describes a single process holding VRAM on the GPU.
type GPUProcess struct {
	PID     uint32 `json:"pid"`
	Name    string `json:"name"`
	VRAMMiB uint64 `json:"vram_mib"`
	Ignored bool   `json:"ignored"`
}

// Result is returned by Detector.Check on each poll interval.
type Result struct {
	NVMLActive    bool
	NVMLDetail    string
	D3DFullscreen bool
	Processes     []GPUProcess
}

// Detector checks local GPU and fullscreen state.
type Detector interface {
	Check(ctx context.Context) (Result, error)
}

// Options configures the Windows GPU/D3D detector.
type Options struct {
	VRAMThresholdMiB uint64
	IgnoreProcesses  []string
	EnableNVML       bool
	EnableD3D        bool
}

// DefaultIgnoreProcesses returns baseline Windows desktop and inference processes
// that should not trigger game-mode pauses.
func DefaultIgnoreProcesses() []string {
	return []string{
		"dwm.exe",
		"csrss.exe",
		"explorer.exe",
		"shellexperiencehost.exe",
		"searchhost.exe",
		"startmenuexperiencehost.exe",
		"textinputhost.exe",
		"lockapp.exe",
		"applicationframehost.exe",
		"chrome.exe",
		"msedge.exe",
		"firefox.exe",
		"zen.exe",
		"steam.exe",
		"steamwebhelper.exe",
		"discord.exe",
		"sunshine.exe",
		"obs64.exe",
		"basalt.exe",
		"python.exe",
		"uv.exe",
		"nvcontainer.exe",
		"nvidia overlay.exe",
		"shale.exe",
	}
}
