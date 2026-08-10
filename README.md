# Camera Monitor

A lightweight Windows desktop application for live monitoring of multiple IP cameras. It embeds [go2rtc](https://github.com/AlexxIT/go2rtc) as a media server and renders all streams in a single borderless WebView2 window.

## Features

- **Auto-discovery** — scans your local subnet for DVRIP cameras (port 34567) on first run
- **One-time credentials** — prompts once for username/password, then saves them to `config.json`
- **Auto-download go2rtc** — fetches `go2rtc.exe` from GitHub if not already present
- Per-stream health monitoring with automatic reconnect and exponential backoff
- Freeze detection and live-edge drift correction
- Single-stream audio toggle per camera
- Multi-monitor support with cursor-follow mode
- Borderless fullscreen or windowed mode

## Requirements

- Windows 10 / 11 (64-bit)
- [WebView2 Runtime](https://developer.microsoft.com/en-us/microsoft-edge/webview2/) — pre-installed on Windows 11; downloadable for Windows 10
- Internet access on first run (to download `go2rtc.exe`) — or place it manually in the same folder

## Quick Start

1. Download the latest release or [build from source](#building).
2. Place `camera-monitor.exe` and `config.json` in the same folder.
3. Run `camera-monitor.exe` from a terminal.
4. On first run with no cameras configured, you will be prompted:
   ```
   Camera username [admin]:
   Camera password:
   ```
5. The app scans your local subnet for cameras and saves everything to `config.json`.
6. The monitoring window opens automatically.

> **Tip:** Assign static IP addresses to your cameras in the DVR/NVR network settings (or via DHCP reservations on your router). This ensures cameras are always found at the same address after a reboot.

## Configuration

`config.json` is created/updated automatically. You can also edit it manually.

```json
{
  "cameras": [],
  "port": 7420,
  "go2rtc_url": "http://127.0.0.1:1984",
  "window": {
    "title": "Camera Monitor",
    "fullscreen": true,
    "fullscreen_mode": "borderless",
    "display_index": 1,
    "follow_cursor": true,
    "always_on_top": true
  },
  "layout": {
    "columns": 3,
    "gap": 12,
    "padding": 16,
    "aspect_ratio": "16/9"
  },
  "reconnect_delay_ms": 5000
}
```

| Field | Description |
|---|---|
| `cameras` | Camera list. Leave empty for auto-discovery on next start. |
| `credentials` | Saved username/password (populated automatically, do not commit). |
| `window.fullscreen` | `true` for borderless fullscreen, `false` for windowed. |
| `window.fullscreen_mode` | `"borderless"` (default) or `"maximized"`. |
| `window.display_index` | Monitor index (0-based) when `follow_cursor` is false. |
| `window.follow_cursor` | Open on the monitor where the mouse cursor is. |
| `layout.columns` | Number of grid columns. `0` = auto-fit to window ratio. |
| `reconnect_delay_ms` | Base reconnect delay; uses exponential backoff. |

### Manual camera entry

Add cameras directly instead of using auto-discovery:

```json
"cameras": [
  {
    "id": "0",
    "name": "Front Door",
    "url": "dvrip://admin:password@192.168.1.100?channel=0&subtype=0"
  },
  {
    "id": "1",
    "name": "Backyard",
    "url": "rtsp://admin:password@192.168.1.101:554/stream1",
    "hidden": false
  }
]
```

The `url` field accepts any protocol supported by go2rtc: `dvrip://`, `rtsp://`, `rtmp://`, `http://` (MJPEG), etc. Set `"hidden": true` to disable a camera without removing it.

## Building

Requires Go 1.21+ and the WebView2 SDK (pulled automatically via `go mod`).

```powershell
go build -o camera-monitor.exe .
```

To suppress the console window (production build):

```powershell
go build -ldflags="-H windowsgui" -o camera-monitor.exe .
```

> Note: the console window is needed for the first-run credential prompt. With `-H windowsgui` the app runs silently — only useful when cameras are already configured in `config.json`.

## .gitignore recommendation

```
go2rtc.exe
go2rtc.yaml
```

Keep `config.json` tracked as a template but avoid committing it after credentials are saved (add it to `.gitignore` or use a separate `config.local.json`).

## License

MIT
