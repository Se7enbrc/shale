//go:build windows

package detect

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	nvmlSuccess                 = 0
	nvmlErrorInsufficientSize   = 7
	qunsRunningD3DFullScreen    = 3
	processQueryLimitedInfo     = 0x1000
	nvmlValueNotAvailable uint64 = ^uint64(0)
)

// nvmlProcessInfo matches nvmlProcessInfo_v2_t / nvmlProcessInfo_t (24 bytes on amd64).
type nvmlProcessInfo struct {
	PID               uint32
	_                 uint32
	UsedGPUMemory     uint64
	GPUInstanceID     uint32
	ComputeInstanceID uint32
}

type windowsDetector struct {
	opts   Options
	ignore map[string]struct{}
	log    *slog.Logger

	mu       sync.Mutex
	nvmlInit bool
	nvmlDead bool

	nvmlDLL       *syscall.LazyDLL
	procInit      *syscall.LazyProc
	procDevCount  *syscall.LazyProc
	procDevHandle *syscall.LazyProc
	procGfxV3     *syscall.LazyProc
	procGfxV2     *syscall.LazyProc
	procCmpV3     *syscall.LazyProc
	procCmpV2     *syscall.LazyProc

	shell32DLL    *syscall.LazyDLL
	procQUNS      *syscall.LazyProc
	kernel32DLL   *syscall.LazyDLL
	procOpenProc  *syscall.LazyProc
	procQueryName *syscall.LazyProc
	procCloseHnd  *syscall.LazyProc
}

// New creates a Windows GPU (NVML) and D3D fullscreen detector.
func New(opts Options, log *slog.Logger) Detector {
	if opts.VRAMThresholdMiB == 0 {
		opts.VRAMThresholdMiB = 256
	}
	if log == nil {
		log = slog.Default()
	}
	ign := make(map[string]struct{})
	for _, name := range DefaultIgnoreProcesses() {
		ign[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
	}
	for _, name := range opts.IgnoreProcesses {
		n := strings.ToLower(strings.TrimSpace(name))
		if n != "" {
			ign[n] = struct{}{}
		}
	}

	nvml := syscall.NewLazyDLL("nvml.dll")
	shell32 := syscall.NewLazyDLL("shell32.dll")
	kernel32 := syscall.NewLazyDLL("kernel32.dll")

	return &windowsDetector{
		opts:          opts,
		ignore:        ign,
		log:           log,
		nvmlDLL:       nvml,
		procInit:      nvml.NewProc("nvmlInit_v2"),
		procDevCount:  nvml.NewProc("nvmlDeviceGetCount_v2"),
		procDevHandle: nvml.NewProc("nvmlDeviceGetHandleByIndex_v2"),
		procGfxV3:     nvml.NewProc("nvmlDeviceGetGraphicsRunningProcesses_v3"),
		procGfxV2:     nvml.NewProc("nvmlDeviceGetGraphicsRunningProcesses_v2"),
		procCmpV3:     nvml.NewProc("nvmlDeviceGetComputeRunningProcesses_v3"),
		procCmpV2:     nvml.NewProc("nvmlDeviceGetComputeRunningProcesses_v2"),
		shell32DLL:    shell32,
		procQUNS:      shell32.NewProc("SHQueryUserNotificationState"),
		kernel32DLL:   kernel32,
		procOpenProc:  kernel32.NewProc("OpenProcess"),
		procQueryName: kernel32.NewProc("QueryFullProcessImageNameW"),
		procCloseHnd:  kernel32.NewProc("CloseHandle"),
	}
}

func (d *windowsDetector) Check(_ context.Context) (Result, error) {
	var res Result

	if d.opts.EnableD3D {
		res.D3DFullscreen = d.checkD3DFullscreen()
	}

	if d.opts.EnableNVML {
		procs, trigger, err := d.checkNVML()
		if err != nil {
			d.log.Warn("nvml check error", "error", err)
		} else {
			res.Processes = procs
			if trigger != "" {
				res.NVMLActive = true
				res.NVMLDetail = trigger
			}
		}
	}

	return res, nil
}

func (d *windowsDetector) checkD3DFullscreen() bool {
	if err := d.procQUNS.Find(); err != nil {
		return false
	}
	var state uint32
	hr, _, _ := d.procQUNS.Call(uintptr(unsafe.Pointer(&state)))
	return hr == 0 && state == qunsRunningD3DFullScreen
}

func (d *windowsDetector) ensureNVML() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.nvmlInit {
		return true
	}
	if d.nvmlDead {
		return false
	}
	if err := d.procInit.Find(); err != nil {
		d.log.Warn("nvml.dll not available, disabling NVML watcher", "error", err)
		d.nvmlDead = true
		return false
	}
	ret, _, _ := d.procInit.Call()
	if ret != nvmlSuccess {
		d.log.Warn("nvmlInit_v2 failed, disabling NVML watcher", "code", ret)
		d.nvmlDead = true
		return false
	}
	d.nvmlInit = true
	return true
}

func (d *windowsDetector) checkNVML() ([]GPUProcess, string, error) {
	if !d.ensureNVML() {
		return nil, "", nil
	}

	var count uint32
	ret, _, _ := d.procDevCount.Call(uintptr(unsafe.Pointer(&count)))
	if ret != nvmlSuccess {
		return nil, "", fmt.Errorf("nvmlDeviceGetCount_v2 failed: %d", ret)
	}

	seen := make(map[uint32]GPUProcess)
	for i := uint32(0); i < count; i++ {
		var handle uintptr
		ret, _, _ := d.procDevHandle.Call(uintptr(i), uintptr(unsafe.Pointer(&handle)))
		if ret != nvmlSuccess {
			continue
		}
		for _, info := range d.queryProcesses(handle, d.procGfxV3, d.procGfxV2) {
			d.recordProc(seen, info)
		}
		for _, info := range d.queryProcesses(handle, d.procCmpV3, d.procCmpV2) {
			d.recordProc(seen, info)
		}
	}

	procs := make([]GPUProcess, 0, len(seen))
	var triggers []string
	for _, p := range seen {
		procs = append(procs, p)
		if !p.Ignored && p.VRAMMiB >= d.opts.VRAMThresholdMiB {
			triggers = append(triggers, fmt.Sprintf("%s (%d MiB)", p.Name, p.VRAMMiB))
		}
	}

	return procs, strings.Join(triggers, ", "), nil
}

func (d *windowsDetector) queryProcesses(handle uintptr, primary, fallback *syscall.LazyProc) []nvmlProcessInfo {
	proc := primary
	if err := proc.Find(); err != nil {
		proc = fallback
		if err := proc.Find(); err != nil {
			return nil
		}
	}

	buf := make([]nvmlProcessInfo, 64)
	n := uint32(len(buf))
	ret, _, _ := proc.Call(handle, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&buf[0])))
	if ret == nvmlErrorInsufficientSize && n > 0 {
		buf = make([]nvmlProcessInfo, n)
		ret, _, _ = proc.Call(handle, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&buf[0])))
	}
	if ret != nvmlSuccess || n == 0 {
		return nil
	}
	return buf[:n]
}

func (d *windowsDetector) recordProc(seen map[uint32]GPUProcess, info nvmlProcessInfo) {
	vramMiB := uint64(0)
	if info.UsedGPUMemory != nvmlValueNotAvailable {
		vramMiB = info.UsedGPUMemory / (1024 * 1024)
	}
	if prev, ok := seen[info.PID]; ok {
		if vramMiB > prev.VRAMMiB {
			prev.VRAMMiB = vramMiB
			seen[info.PID] = prev
		}
		return
	}
	name := d.processName(info.PID)
	_, ignored := d.ignore[strings.ToLower(name)]
	seen[info.PID] = GPUProcess{
		PID:     info.PID,
		Name:    name,
		VRAMMiB: vramMiB,
		Ignored: ignored,
	}
}

func (d *windowsDetector) processName(pid uint32) string {
	h, _, _ := d.procOpenProc.Call(processQueryLimitedInfo, 0, uintptr(pid))
	if h == 0 {
		return fmt.Sprintf("pid-%d", pid)
	}
	defer d.procCloseHnd.Call(h)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	ok, _, _ := d.procQueryName.Call(h, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
	if ok == 0 || size == 0 {
		return fmt.Sprintf("pid-%d", pid)
	}
	full := syscall.UTF16ToString(buf[:size])
	return filepath.Base(full)
}
