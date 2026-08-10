package main

import (
	"archive/zip"
	"bufio"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	webview "github.com/jchv/go-webview2"
)

type Camera struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	Hidden bool   `json:"hidden"`
}

type ThemeConfig struct {
	Background string `json:"background"`
	Border     string `json:"border"`
	Text       string `json:"text"`
	Success    string `json:"success"`
	Warning    string `json:"warning"`
	Error      string `json:"error"`
}

type LayoutConfig struct {
	MinWidth    int    `json:"min_width"`
	Gap         int    `json:"gap"`
	Padding     int    `json:"padding"`
	AspectRatio string `json:"aspect_ratio"`
	Columns     int    `json:"columns"`
}

type WindowConfig struct {
	Title          string `json:"title"`
	Fullscreen     bool   `json:"fullscreen"`
	FullscreenMode string `json:"fullscreen_mode"`
	DisplayIndex   int    `json:"display_index"`
	FollowCursor   bool   `json:"follow_cursor"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	X              int    `json:"x"`
	Y              int    `json:"y"`
	AlwaysOnTop    bool   `json:"always_on_top"`
	HideCursor     bool   `json:"hide_cursor"`
}

type SavedCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type Config struct {
	Cameras        []Camera          `json:"cameras"`
	Credentials    *SavedCredentials `json:"credentials,omitempty"`
	Port           int               `json:"port"`
	Go2RTCURL      string            `json:"go2rtc_url"`
	Window         WindowConfig      `json:"window"`
	Theme          ThemeConfig       `json:"theme"`
	Layout         LayoutConfig      `json:"layout"`
	ReconnectDelay int               `json:"reconnect_delay_ms"`
}

type templateData struct {
	Title          string
	Cameras        []Camera
	Go2RTCURL      string
	HideCursor     bool
	Theme          ThemeConfig
	ReconnectDelay int
	Layout         LayoutConfig
	Fullscreen     bool
}

type monitorBounds struct {
	left   int32
	top    int32
	right  int32
	bottom int32
}

type Manager struct {
	config        Config
	exeDir        string
	go2rtcCmd     *exec.Cmd
	go2rtcManaged bool
	httpServer    *http.Server
	uiTemplate    *template.Template
	monitors      []monitorBounds
	go2rtcMonitor chan struct{}
	stopMonitor   chan struct{}
}

//go:embed ui/index.html
var uiFS embed.FS

var (
	user32                         = syscall.NewLazyDLL("user32.dll")
	shcore                         = syscall.NewLazyDLL("Shcore.dll")
	dwmapi                         = syscall.NewLazyDLL("dwmapi.dll")
	procSetWindowPos               = user32.NewProc("SetWindowPos")
	procGetSystemMetrics           = user32.NewProc("GetSystemMetrics")
	procShowWindow                 = user32.NewProc("ShowWindow")
	procSetWindowLongPtr           = user32.NewProc("SetWindowLongPtrW")
	procGetWindowLongPtr           = user32.NewProc("GetWindowLongPtrW")
	procEnumDisplayMonitors        = user32.NewProc("EnumDisplayMonitors")
	procGetMonitorInfo             = user32.NewProc("GetMonitorInfoW")
	procSetForegroundWindow        = user32.NewProc("SetForegroundWindow")
	procSetProcessDpiAwarenessCtx  = user32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDpiAwareness     = shcore.NewProc("SetProcessDpiAwareness")
	procSetProcessDPIAwareFallback = user32.NewProc("SetProcessDPIAware")
	procGetCursorPos               = user32.NewProc("GetCursorPos")
	procDwmSetWindowAttribute      = dwmapi.NewProc("DwmSetWindowAttribute")
)

const (
	SM_CXSCREEN = 0
	SM_CYSCREEN = 1

	SW_SHOW     = 5
	SW_MAXIMIZE = 3

	SWP_NOACTIVATE   = 0x0010
	SWP_NOZORDER     = 0x0004
	SWP_FRAMECHANGED = 0x0020
	SWP_SHOWWINDOW   = 0x0040
	SWP_NOMOVE       = 0x0002
	SWP_NOSIZE       = 0x0001

	GWL_STYLE   = -16
	GWL_EXSTYLE = -20

	WS_CAPTION          = 0x00C00000
	WS_THICKFRAME       = 0x00040000
	WS_EX_DLGMODALFRAME = 0x00000001
	WS_EX_WINDOWEDGE    = 0x00000100
	WS_EX_CLIENTEDGE    = 0x00000200
	WS_EX_STATICEDGE    = 0x00020000

	DWMWA_USE_IMMERSIVE_DARK_MODE = 20
	DWMWA_CAPTION_COLOR           = 35
)

const ProcessPerMonitorDPIAware = 2

var dpiAwarenessPerMonitorV2 = uintptr(^uint64(3))

var (
	hwndTopMost     = uintptr(^uint32(0))
	gwlStyleIndex   = int32(GWL_STYLE)
	gwlExStyleIndex = int32(GWL_EXSTYLE)
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Println("Camera Monitor - Starting...")
	enableDPIAwareness()

	manager := &Manager{}
	if err := manager.init(); err != nil {
		log.Fatalf("failed to initialize: %v", err)
	}

	manager.prepareSignalHandler()

	if err := manager.generateGo2RTCConfig(); err != nil {
		log.Fatalf("failed to generate go2rtc config: %v", err)
	}

	if err := manager.startGo2RTC(); err != nil {
		log.Fatalf("failed to start go2rtc: %v", err)
	}

	if err := manager.waitForGo2RTC(); err != nil {
		log.Fatalf("go2rtc not ready: %v", err)
	}

	go manager.monitorGo2RTC()

	if err := manager.startWebServer(); err != nil {
		log.Fatalf("failed to start web server: %v", err)
	}

	manager.openWebview()

	manager.cleanup()
}

func (m *Manager) init() error {
	workDir, err := os.Getwd()
	if err != nil {
		return err
	}
	m.exeDir = workDir

	configPath := filepath.Join(workDir, "config.json")
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		exePath, err := os.Executable()
		if err != nil {
			return err
		}
		m.exeDir = filepath.Dir(exePath)
	}

	m.go2rtcMonitor = make(chan struct{})
	m.stopMonitor = make(chan struct{})

	if err := m.loadConfig(); err != nil {
		return err
	}

	if len(m.config.Cameras) == 0 {
		if err := m.discoverAndSaveCameras(); err != nil {
			log.Printf("camera auto-discovery failed: %v", err)
		}
	}

	tmpl, err := template.ParseFS(uiFS, "ui/index.html")
	if err != nil {
		return err
	}
	m.uiTemplate = tmpl

	if err := m.refreshMonitors(); err != nil {
		log.Printf("unable to enumerate monitors: %v", err)
	}

	return nil
}

func (m *Manager) loadConfig() error {
	configPath := filepath.Join(m.exeDir, "config.json")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	if err := json.Unmarshal(data, &m.config); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}

	if m.config.Port == 0 {
		m.config.Port = 7420
	}
	if m.config.Go2RTCURL == "" {
		m.config.Go2RTCURL = "http://127.0.0.1:1984"
	}
	if m.config.ReconnectDelay == 0 {
		m.config.ReconnectDelay = 4000
	}
	if m.config.Window.Title == "" {
		m.config.Window.Title = "Camera Monitor"
	}
	if m.config.Window.Fullscreen == false && (m.config.Window.Width == 0 || m.config.Window.Height == 0) {
		// default size when not fullscreen
		m.config.Window.Width = 1280
		m.config.Window.Height = 720
	}
	if m.config.Window.Fullscreen {
		m.config.Window.Width = 0
		m.config.Window.Height = 0
	}
	if strings.TrimSpace(m.config.Window.FullscreenMode) == "" {
		m.config.Window.FullscreenMode = "borderless"
	}
	if m.config.Theme.Background == "" {
		m.config.Theme.Background = "#1e1e1e"
	}
	if m.config.Theme.Border == "" {
		m.config.Theme.Border = "#3e3e42"
	}
	if m.config.Theme.Text == "" {
		m.config.Theme.Text = "#cccccc"
	}
	if m.config.Theme.Success == "" {
		m.config.Theme.Success = "#89d185"
	}
	if m.config.Theme.Warning == "" {
		m.config.Theme.Warning = "#dcdcaa"
	}
	if m.config.Theme.Error == "" {
		m.config.Theme.Error = "#f48771"
	}
	if m.config.Layout.MinWidth == 0 {
		m.config.Layout.MinWidth = 360
	}
	if m.config.Layout.Gap == 0 {
		m.config.Layout.Gap = 8
	}
	if m.config.Layout.Padding == 0 {
		m.config.Layout.Padding = 8
	}
	if strings.TrimSpace(m.config.Layout.AspectRatio) == "" {
		m.config.Layout.AspectRatio = "16/9"
	}
	if m.config.Layout.Columns == 0 {
		m.config.Layout.Columns = 4
	}
	if m.config.Layout.Columns < 0 {
		m.config.Layout.Columns = 0
	}

	log.Printf("Loaded %d cameras", len(m.visibleCameras()))
	return nil
}

func (m *Manager) visibleCameras() []Camera {
	result := make([]Camera, 0, len(m.config.Cameras))
	for _, cam := range m.config.Cameras {
		if cam.Hidden {
			continue
		}
		result = append(result, cam)
	}
	return result
}

func (m *Manager) saveConfig() error {
	configPath := filepath.Join(m.exeDir, "config.json")
	data, err := json.MarshalIndent(m.config, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(configPath, data, 0644); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	log.Printf("Config saved to %s", configPath)
	return nil
}

var stdinReader = bufio.NewReader(os.Stdin)

func (m *Manager) discoverAndSaveCameras() error {
	log.Println("No cameras configured — starting auto-discovery")

	creds := m.config.Credentials
	if creds == nil || creds.Username == "" {
		username, password := promptCredentials()
		creds = &SavedCredentials{Username: username, Password: password}
		m.config.Credentials = creds
	} else {
		log.Printf("Using saved credentials for user %q", creds.Username)
	}

	subnets, err := detectLocalSubnets()
	if err != nil || len(subnets) == 0 {
		if err != nil {
			log.Printf("Could not auto-detect subnets: %v", err)
		}
		fmt.Print("Enter subnet to scan (e.g. 192.168.1): ")
		line, _ := stdinReader.ReadString('\n')
		subnet := strings.TrimSpace(line)
		if subnet == "" {
			return errors.New("no subnet provided")
		}
		subnets = []string{subnet}
	} else {
		log.Printf("Detected %d subnet(s): %s", len(subnets), strings.Join(subnets, ", "))
	}

	log.Printf("Scanning port 34567 on all subnets, please wait...")
	var ips []string
	for _, subnet := range subnets {
		log.Printf("  scanning %s.0/24...", subnet)
		for _, ip := range scanDVRIPCameras(subnet) {
			ips = append(ips, ip)
		}
	}

	if len(ips) == 0 {
		return fmt.Errorf("no cameras found on any scanned subnet (%s)", strings.Join(subnets, ", "))
	}

	log.Printf("Found %d camera(s): %s", len(ips), strings.Join(ips, ", "))

	cameras := make([]Camera, len(ips))
	for i, ip := range ips {
		cameras[i] = Camera{
			ID:   strconv.Itoa(i),
			Name: fmt.Sprintf("Camera %d", i+1),
			URL:  buildCameraURL(creds.Username, creds.Password, ip),
		}
	}
	m.config.Cameras = cameras

	if err := m.saveConfig(); err != nil {
		return fmt.Errorf("save config: %w", err)
	}

	log.Printf("Saved %d camera(s) and credentials to config.json", len(cameras))
	return nil
}

func promptCredentials() (string, string) {
	fmt.Print("Camera username [admin]: ")
	username, _ := stdinReader.ReadString('\n')
	username = strings.TrimSpace(username)
	if username == "" {
		username = "admin"
	}

	fmt.Print("Camera password: ")
	password, _ := stdinReader.ReadString('\n')
	password = strings.TrimSpace(password)

	return username, password
}

func detectLocalSubnets() ([]string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var subnets []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() {
				continue
			}
			parts := strings.Split(ip4.String(), ".")
			if len(parts) != 4 {
				continue
			}
			prefix := parts[0] + "." + parts[1] + "." + parts[2]
			if !seen[prefix] {
				seen[prefix] = true
				subnets = append(subnets, prefix)
			}
		}
	}
	if len(subnets) == 0 {
		return nil, errors.New("no suitable IPv4 interface found")
	}
	return subnets, nil
}

func scanDVRIPCameras(subnet string) []string {
	const (
		dvripPort = "34567"
		timeout   = 500 * time.Millisecond
		workers   = 64
	)

	jobs := make(chan string, 254)
	results := make(chan string, 254)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ip := range jobs {
				conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, dvripPort), timeout)
				if err == nil {
					conn.Close()
					results <- ip
				}
			}
		}()
	}

	for i := 1; i <= 254; i++ {
		jobs <- fmt.Sprintf("%s.%d", subnet, i)
	}
	close(jobs)

	go func() {
		wg.Wait()
		close(results)
	}()

	var found []string
	for ip := range results {
		found = append(found, ip)
	}
	sort.Strings(found)
	return found
}

func buildCameraURL(username, password, host string) string {
	return fmt.Sprintf("dvrip://%s:%s@%s?channel=0&subtype=0",
		urlEncodeCredPart(username), urlEncodeCredPart(password), host)
}

func urlEncodeCredPart(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '@', '#', ':', '/', '?', '&', '=', '%', '+', ' ':
			b.WriteByte('%')
			b.WriteByte("0123456789ABCDEF"[c>>4])
			b.WriteByte("0123456789ABCDEF"[c&0xf])
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func (m *Manager) prepareSignalHandler() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ch
		log.Println("Received stop signal")
		m.cleanup()
		os.Exit(0)
	}()
}

func (m *Manager) generateGo2RTCConfig() error {
	builder := &strings.Builder{}
	builder.WriteString("api:\n  listen: \":1984\"\n  origin: \"*\"\n\n")
	builder.WriteString("rtsp:\n  listen: \":8554\"\n\n")
	builder.WriteString("log:\n  level: info\n  format: text\n\n")
	builder.WriteString("streams:\n")

	visibleCams := m.visibleCameras()
	for _, cam := range visibleCams {
		if cam.ID == "" || cam.URL == "" {
			log.Printf("Skipping camera %q: empty ID or URL", cam.Name)
			continue
		}
		streamID := fmt.Sprintf("camera%s", cam.ID)
		encodedURL := strings.ReplaceAll(cam.URL, "#", "%23")
		builder.WriteString(fmt.Sprintf("  %s:\n    - %s\n", streamID, encodedURL))
	}
	builder.WriteString("ffmpeg:\n  bin: ffmpeg\n  global: \"-hide_banner -fflags nobuffer -flags low_delay -probesize 32 -analyzeduration 0\"\n  rtsp: \"-stimeout 10000000 -rtsp_transport tcp -fflags +genpts\"\n")

	configPath := filepath.Join(m.exeDir, "go2rtc.yaml")
	if err := os.WriteFile(configPath, []byte(builder.String()), 0644); err != nil {
		return fmt.Errorf("write go2rtc.yaml: %w", err)
	}

	log.Printf("go2rtc.yaml written (%d stream(s))", len(visibleCams))
	return nil
}

func (m *Manager) startGo2RTC() error {
	if m.isGo2RTCRunning() {
		log.Println("go2rtc already running, skipping start")
		m.go2rtcManaged = false
		return nil
	}

	go2rtcPath := filepath.Join(m.exeDir, "go2rtc.exe")
	if _, err := os.Stat(go2rtcPath); err != nil {
		log.Println("go2rtc.exe not found — downloading...")
		if dlErr := downloadGo2RTC(go2rtcPath); dlErr != nil {
			return fmt.Errorf("go2rtc not found and download failed: %w", dlErr)
		}
	}

	configPath := filepath.Join(m.exeDir, "go2rtc.yaml")
	cmd := exec.Command(go2rtcPath, "-c", configPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Dir = m.exeDir

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start go2rtc: %w", err)
	}

	m.go2rtcCmd = cmd
	m.go2rtcManaged = true
	log.Printf("go2rtc started (pid %d)", cmd.Process.Pid)
	return nil
}

func downloadGo2RTC(destPath string) error {
	const downloadURL = "https://github.com/AlexxIT/go2rtc/releases/latest/download/go2rtc_win64.zip"
	log.Println("Downloading go2rtc from GitHub releases...")

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Get(downloadURL)
	if err != nil {
		return fmt.Errorf("download request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}

	zipPath := destPath + ".zip.tmp"
	f, err := os.Create(zipPath)
	if err != nil {
		return fmt.Errorf("create temp zip: %w", err)
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		f.Close()
		os.Remove(zipPath)
		return fmt.Errorf("write download: %w", err)
	}
	f.Close()
	defer os.Remove(zipPath)

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()

	for _, zf := range zr.File {
		if zf.Name != "go2rtc.exe" {
			continue
		}
		src, err := zf.Open()
		if err != nil {
			return fmt.Errorf("open zip entry: %w", err)
		}
		tmpPath := destPath + ".tmp"
		out, err := os.Create(tmpPath)
		if err != nil {
			src.Close()
			return fmt.Errorf("create exe: %w", err)
		}
		if _, err := io.Copy(out, src); err != nil {
			out.Close()
			src.Close()
			os.Remove(tmpPath)
			return fmt.Errorf("extract exe: %w", err)
		}
		out.Close()
		src.Close()
		if err := os.Rename(tmpPath, destPath); err != nil {
			os.Remove(tmpPath)
			return fmt.Errorf("rename exe: %w", err)
		}
		log.Println("go2rtc downloaded and extracted successfully")
		return nil
	}

	return errors.New("go2rtc.exe not found in zip archive")
}

func (m *Manager) isGo2RTCRunning() bool {
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(strings.TrimSuffix(m.config.Go2RTCURL, "/") + "/api/streams")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (m *Manager) waitForGo2RTC() error {
	client := &http.Client{Timeout: 1 * time.Second}
	url := strings.TrimSuffix(m.config.Go2RTCURL, "/") + "/api/streams"
	for i := 0; i < 40; i++ {
		resp, err := client.Get(url)
		if err == nil && resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			log.Println("go2rtc is ready")
			time.Sleep(1500 * time.Millisecond)
			return nil
		}
		if resp != nil {
			resp.Body.Close()
		}
		time.Sleep(500 * time.Millisecond)
	}
	return errors.New("timeout waiting for go2rtc")
}

func (m *Manager) monitorGo2RTC() {
	if !m.go2rtcManaged {
		log.Println("go2rtc not managed by this process, skipping health monitor")
		return
	}

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	consecutiveFailures := 0
	const maxFailures = 3

	log.Println("go2rtc health monitor started")

	for {
		select {
		case <-m.stopMonitor:
			log.Println("go2rtc health monitor stopped")
			return
		case <-ticker.C:
			if !m.isGo2RTCRunning() {
				consecutiveFailures++
				log.Printf("go2rtc health check failed (%d/%d)", consecutiveFailures, maxFailures)

				if consecutiveFailures >= maxFailures {
					log.Println("Restarting go2rtc...")
					m.restartGo2RTC()
					consecutiveFailures = 0
				}
			} else {
				if consecutiveFailures > 0 {
					log.Println("go2rtc health check recovered")
				}
				consecutiveFailures = 0
			}
		}
	}
}

func (m *Manager) restartGo2RTC() {
	if m.go2rtcCmd != nil && m.go2rtcCmd.Process != nil {
		log.Println("Stopping existing go2rtc process...")
		if err := m.go2rtcCmd.Process.Kill(); err != nil {
			log.Printf("Failed to kill go2rtc: %v", err)
		}
		m.go2rtcCmd.Wait()
		time.Sleep(2 * time.Second)
	}

	log.Println("Starting new go2rtc instance...")
	if err := m.startGo2RTC(); err != nil {
		log.Printf("Failed to restart go2rtc: %v", err)
		return
	}

	if err := m.waitForGo2RTC(); err != nil {
		log.Printf("go2rtc not ready after restart: %v", err)
		return
	}

	log.Println("go2rtc restarted successfully")
}

func (m *Manager) startWebServer() error {
	addr := fmt.Sprintf("127.0.0.1:%d", m.config.Port)
	mux := http.NewServeMux()
	mux.HandleFunc("/", m.handleIndex)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	server := &http.Server{Addr: addr, Handler: mux}
	m.httpServer = server

	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			conn.Close()
			log.Printf("UI server ready on http://%s", addr)
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return errors.New("ui server did not start")
}

func (m *Manager) handleIndex(w http.ResponseWriter, r *http.Request) {
	data := templateData{
		Title:          m.config.Window.Title,
		Cameras:        m.visibleCameras(),
		Go2RTCURL:      strings.TrimSuffix(m.config.Go2RTCURL, "/"),
		HideCursor:     m.config.Window.HideCursor,
		Theme:          m.config.Theme,
		ReconnectDelay: m.config.ReconnectDelay,
		Layout:         m.config.Layout,
		Fullscreen:     m.config.Window.Fullscreen,
	}

	if err := m.uiTemplate.Execute(w, data); err != nil {
		log.Printf("template error: %v", err)
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

func (m *Manager) openWebview() {
	url := fmt.Sprintf("http://127.0.0.1:%d", m.config.Port)
	w := webview.New(false)
	defer w.Destroy()

	w.SetTitle(m.config.Window.Title)
	width, height := m.initialWindowSize()
	w.SetSize(width, height, webview.HintNone)
	w.Navigate(url)

	hwnd := uintptr(w.Window())
	if hwnd != 0 {
		go func() {
			time.Sleep(900 * time.Millisecond)
			m.applyWindowPreferences(hwnd)
		}()
	}

	log.Println("Launching desktop window")
	w.Run()
	log.Println("Window closed")
}

func (m *Manager) initialWindowSize() (int, int) {
	if m.config.Window.Fullscreen {
		bounds := m.fullscreenBounds()
		return int(bounds.right - bounds.left), int(bounds.bottom - bounds.top)
	}
	return m.config.Window.Width, m.config.Window.Height
}

func (m *Manager) applyWindowPreferences(hwnd uintptr) {
	// Enable dark mode title bar
	setDarkModeTitle(hwnd)

	mode := strings.TrimSpace(strings.ToLower(m.config.Window.FullscreenMode))
	borderlessFullscreen := m.config.Window.Fullscreen && (mode == "" || mode == "borderless")

	if borderlessFullscreen {
		setBorderless(hwnd)
	} else {
		restoreWindowDecorations(hwnd)
	}

	x := m.config.Window.X
	y := m.config.Window.Y
	width := m.config.Window.Width
	height := m.config.Window.Height

	if m.config.Window.Fullscreen {
		target := m.fullscreenBounds()
		x = int(target.left)
		y = int(target.top)
		width = int(target.right - target.left)
		height = int(target.bottom - target.top)
	}

	flags := uintptr(SWP_FRAMECHANGED | SWP_SHOWWINDOW)

	z := uintptr(0)
	if m.config.Window.AlwaysOnTop {
		z = hwndTopMost
	}

	procSetWindowPos.Call(hwnd, z, uintptr(x), uintptr(y), uintptr(width), uintptr(height), flags)
	showCmd := uintptr(SW_SHOW)
	if m.config.Window.Fullscreen && !borderlessFullscreen {
		showCmd = uintptr(SW_MAXIMIZE)
	}
	procShowWindow.Call(hwnd, showCmd)
	procSetForegroundWindow.Call(hwnd)
}

func (m *Manager) refreshMonitors() error {
	m.monitors = nil
	cb := syscall.NewCallback(func(hMonitor, _ uintptr, _ uintptr, _ uintptr) uintptr {
		var info struct {
			cbSize    uint32
			rcMonitor struct {
				Left   int32
				Top    int32
				Right  int32
				Bottom int32
			}
			rcWork struct {
				Left   int32
				Top    int32
				Right  int32
				Bottom int32
			}
			dwFlags uint32
		}
		info.cbSize = uint32(unsafe.Sizeof(info))
		if ret, _, err := procGetMonitorInfo.Call(hMonitor, uintptr(unsafe.Pointer(&info))); ret != 0 {
			m.monitors = append(m.monitors, monitorBounds{
				left:   info.rcMonitor.Left,
				top:    info.rcMonitor.Top,
				right:  info.rcMonitor.Right,
				bottom: info.rcMonitor.Bottom,
			})
		} else {
			log.Printf("GetMonitorInfo failed: %v", err)
		}
		return 1
	})

	if r, _, err := procEnumDisplayMonitors.Call(0, 0, cb, 0); r == 0 {
		return err
	}
	return nil
}

func (m *Manager) monitorByIndex(idx int) (monitorBounds, bool) {
	if idx < 0 || idx >= len(m.monitors) {
		return monitorBounds{}, false
	}
	return m.monitors[idx], true
}

func (m *Manager) monitorByPoint(x, y int32) (monitorBounds, bool) {
	for _, bounds := range m.monitors {
		if x >= bounds.left && x < bounds.right && y >= bounds.top && y < bounds.bottom {
			return bounds, true
		}
	}
	return monitorBounds{}, false
}

func (m *Manager) fullscreenBounds() monitorBounds {
	if err := m.refreshMonitors(); err != nil && len(m.monitors) == 0 {
		log.Printf("unable to enumerate monitors: %v", err)
	}

	if m.config.Window.FollowCursor {
		if x, y, err := getCursorPosition(); err == nil {
			if bounds, ok := m.monitorByPoint(x, y); ok {
				return bounds
			}
		} else {
			log.Printf("GetCursorPos failed: %v", err)
		}
	}

	if bounds, ok := m.monitorByIndex(m.config.Window.DisplayIndex); ok {
		return bounds
	}

	if len(m.monitors) > 0 {
		return m.monitors[0]
	}

	return monitorBounds{
		left:   0,
		top:    0,
		right:  int32(getSystemMetric(SM_CXSCREEN)),
		bottom: int32(getSystemMetric(SM_CYSCREEN)),
	}
}

func getCursorPosition() (int32, int32, error) {
	var pt struct {
		X int32
		Y int32
	}
	if procGetCursorPos == nil {
		return 0, 0, errors.New("GetCursorPos unavailable")
	}
	if ret, _, err := procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt))); ret == 0 {
		if err != syscall.Errno(0) {
			return 0, 0, err
		}
		return 0, 0, errors.New("GetCursorPos failed")
	}
	return pt.X, pt.Y, nil
}

func setDarkModeTitle(hwnd uintptr) {
	if hwnd == 0 {
		return
	}

	// Try to set dark mode (Windows 10 build 19041+)
	darkMode := int32(1)
	procDwmSetWindowAttribute.Call(
		hwnd,
		uintptr(DWMWA_USE_IMMERSIVE_DARK_MODE),
		uintptr(unsafe.Pointer(&darkMode)),
		unsafe.Sizeof(darkMode),
	)

	// Set custom caption color to match background (#1e1e1e = RGB(30, 30, 30))
	// Color format is 0x00BBGGRR
	captionColor := uint32(0x001e1e1e)
	procDwmSetWindowAttribute.Call(
		hwnd,
		uintptr(DWMWA_CAPTION_COLOR),
		uintptr(unsafe.Pointer(&captionColor)),
		unsafe.Sizeof(captionColor),
	)
}

func setBorderless(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	style, _, _ := procGetWindowLongPtr.Call(hwnd, uintptr(gwlStyleIndex))
	newStyle := style &^ uintptr(WS_CAPTION|WS_THICKFRAME)
	procSetWindowLongPtr.Call(hwnd, uintptr(gwlStyleIndex), newStyle)

	exStyle, _, _ := procGetWindowLongPtr.Call(hwnd, uintptr(gwlExStyleIndex))
	newEx := exStyle &^ uintptr(WS_EX_DLGMODALFRAME|WS_EX_WINDOWEDGE|WS_EX_CLIENTEDGE|WS_EX_STATICEDGE)
	procSetWindowLongPtr.Call(hwnd, uintptr(gwlExStyleIndex), newEx)
}

func restoreWindowDecorations(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	style, _, _ := procGetWindowLongPtr.Call(hwnd, uintptr(gwlStyleIndex))
	newStyle := style | uintptr(WS_CAPTION|WS_THICKFRAME)
	procSetWindowLongPtr.Call(hwnd, uintptr(gwlStyleIndex), newStyle)

	exStyle, _, _ := procGetWindowLongPtr.Call(hwnd, uintptr(gwlExStyleIndex))
	newEx := exStyle | uintptr(WS_EX_WINDOWEDGE|WS_EX_CLIENTEDGE|WS_EX_STATICEDGE)
	procSetWindowLongPtr.Call(hwnd, uintptr(gwlExStyleIndex), newEx)
}

func getSystemMetric(metric int) int32 {
	val, _, _ := procGetSystemMetrics.Call(uintptr(metric))
	return int32(val)
}

func enableDPIAwareness() {
	if procSetProcessDpiAwarenessCtx != nil && procSetProcessDpiAwarenessCtx.Find() == nil {
		if ret, _, err := procSetProcessDpiAwarenessCtx.Call(dpiAwarenessPerMonitorV2); ret != 0 || err == syscall.ERROR_ACCESS_DENIED {
			return
		} else if err != syscall.Errno(0) {
			log.Printf("SetProcessDpiAwarenessContext failed: %v", err)
		}
	}
	if procSetProcessDpiAwareness != nil && procSetProcessDpiAwareness.Find() == nil {
		if ret, _, _ := procSetProcessDpiAwareness.Call(uintptr(ProcessPerMonitorDPIAware)); ret == 0 || ret == 0x80070005 {
			return
		} else {
			log.Printf("SetProcessDpiAwareness failed: 0x%X", ret)
		}
	}
	if procSetProcessDPIAwareFallback != nil && procSetProcessDPIAwareFallback.Find() == nil {
		if ret, _, err := procSetProcessDPIAwareFallback.Call(); ret != 0 || err == syscall.ERROR_ACCESS_DENIED {
			return
		} else if err != syscall.Errno(0) {
			log.Printf("SetProcessDPIAware failed: %v", err)
		}
	}
}

func (m *Manager) cleanup() {
	log.Println("Cleaning up...")

	if m.stopMonitor != nil {
		close(m.stopMonitor)
	}

	if m.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := m.httpServer.Shutdown(ctx); err != nil {
			log.Printf("HTTP server shutdown error: %v", err)
		}
	}

	if m.go2rtcManaged && m.go2rtcCmd != nil && m.go2rtcCmd.Process != nil {
		if err := m.go2rtcCmd.Process.Kill(); err != nil {
			log.Printf("Failed to stop go2rtc: %v", err)
		} else {
			log.Println("go2rtc stopped")
		}
	}

	log.Println("Cleanup complete")
}
