# shale

Lightweight, zero-dependency Windows GPU guard that pauses local LLM inference (such as [Basalt](https://github.com/basalt-ai/basalt)) during Sunshine / Glimmer game-streaming sessions and local at-desk gaming, then resumes cleanly after a cooldown.

## How it works

`shale` runs as a single ~5 MB Go binary (`shale.exe`) with a refcounted hold state machine (`idle` -> `held` -> `cooldown` -> `idle`):

- **Sunshine / Glimmer hooks:** `shale hold --reason sunshine` stops inference *before* the game launches and holds the GPU across game switches; `shale release --reason sunshine` starts the resume cooldown when the stream ends.
- **Local at-desk gaming fallback:** Calls `nvml.dll` and `shell32.dll` (`SHQueryUserNotificationState`) directly via `syscall.NewLazyDLL` (zero CGO) to pause inference if any non-allowlisted GPU process grabs VRAM (`>= 256 MiB`) or enters D3D fullscreen.
- **No VRAM thrashing:** Inference only restarts after all holds are released and stay clear for `--cooldown` (default `60s`).

## Quick start (Windows)

1. Download `shale-windows-amd64.exe` from Releases to `D:\basalt\shale.exe`.
2. Register the headless background daemon Scheduled Task (`S4U`, zero console window):

```powershell
$action = New-ScheduledTaskAction -Execute "D:\basalt\shale.exe" -Argument "daemon --task BasaltServer --process basalt.exe --cooldown 60s" -WorkingDirectory "D:\basalt"
$trigger = New-ScheduledTaskTrigger -AtStartup
$principal = New-ScheduledTaskPrincipal -UserId $env:USERNAME -LogonType S4U -RunLevel Highest
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -RestartCount 3 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit (New-TimeSpan -Days 0)
Register-ScheduledTask -TaskName "ShaleGuard" -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force
Start-ScheduledTask -TaskName "ShaleGuard"
```

3. Add a global prep command in Sunshine (`Configuration -> General -> Global Prep Commands`):
   - **Do Command:** `D:\basalt\shale.exe hold --reason sunshine`
   - **Undo Command:** `D:\basalt\shale.exe release --reason sunshine`

4. Check status anytime:

```powershell
D:\basalt\shale.exe status
```

## Building locally

```bash
go test -v ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o shale.exe ./cmd/shale
```
