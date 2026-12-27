package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

//go:embed ui/*
var uiFS embed.FS

type SysStats struct {
	UptimeSec float64 `json:"uptime"`
	MemFreeKB int     `json:"mem_kb"`
	MemTotKB  int     `json:"mem_total_kb"`
	WifiDBM   int     `json:"wifi_dbm"`
}

type FullState struct {
	Sys    SysStats      `json:"sys"`
	MCU    *MCUTelemetry `json:"mcu"`
	Info   MCUInfo       `json:"info"`
	Lidar  LidarSnapshot `json:"lidar"`
	MQTT   MQTTStatus    `json:"mqtt"`
	LCM    LCMStatus     `json:"lcm"`
	Button ButtonStatus  `json:"button"`
	Power  PowerStatus   `json:"power"`
	Audio  AudioStatus   `json:"audio"`
}

func readSysStats() SysStats {
	var s SysStats
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		fields := strings.Fields(string(b))
		if len(fields) > 0 {
			s.UptimeSec, _ = strconv.ParseFloat(fields[0], 64)
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if fields[0] == "MemAvailable:" {
					s.MemFreeKB, _ = strconv.Atoi(fields[1])
				} else if fields[0] == "MemTotal:" {
					s.MemTotKB, _ = strconv.Atoi(fields[1])
				}
			}
		}
	}
	if b, err := os.ReadFile("/proc/net/wireless"); err == nil {
		lines := strings.Split(string(b), "\n")
		if len(lines) >= 3 {
			fields := strings.Fields(lines[2])
			if len(fields) >= 4 {
				s.WifiDBM, _ = strconv.Atoi(strings.TrimSuffix(fields[3], "."))
			}
		}
	}
	return s
}

func isAllowedHostHeader(hostHdr string) bool {
	if hostHdr == "" {
		return true
	}
	h := hostHdr
	if sh, _, err := net.SplitHostPort(hostHdr); err == nil {
		h = sh
	}
	h = strings.Trim(strings.ToLower(strings.TrimSpace(h)), "[]")
	if h == "" || h == "localhost" || net.ParseIP(h) != nil {
		return true
	}
	if strings.HasPrefix(h, "qihoo") || strings.HasPrefix(h, "360s7") {
		return true
	}
	for _, suf := range []string{".local", ".lan", ".fritz.box", ".home.arpa", ".internal", ".home"} {
		if strings.HasSuffix(h, suf) {
			return true
		}
	}
	return false
}

// securityMiddleware protects the unauthenticated LAN Webapp against DNS-rebinding
// and cross-site request forgery (CSRF) from external websites visited in the user's browser.
func securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")

		if !isAllowedHostHeader(r.Host) {
			http.Error(w, "forbidden host (DNS rebinding protection)", http.StatusForbidden)
			return
		}

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
				http.Error(w, "cross-site request blocked", http.StatusForbidden)
				return
			}
			if orig := r.Header.Get("Origin"); orig != "" {
				u, err := url.Parse(orig)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					http.Error(w, "cross-origin request blocked", http.StatusForbidden)
					return
				}
			} else if ref := r.Header.Get("Referer"); ref != "" {
				u, err := url.Parse(ref)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					http.Error(w, "cross-origin referer blocked", http.StatusForbidden)
					return
				}
			}
		}

		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	_ = json.NewEncoder(w).Encode(v)
}

func queryInt(r *http.Request, key string, def int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func main() {
	mcu := NewMCUManager("/dev/ttyS0")
	mcu.Start()

	lidar := NewLidarManager("/dev/ttyS1")
	audio := NewAudioManager("/userdata/mp3")
	lcmMgr := NewLCMManager(mcu, lidar)
	lcmMgr.audio = audio
	lcmMgr.Start()
	buttons := NewButtonManager(lcmMgr, mcu, lidar, audio)
	buttons.Start()
	power := NewPowerManager(lcmMgr, mcu, lidar, buttons)
	lcmMgr.onWake = power.WakeAllCores
	power.Start()
	wifi := NewWifiManager()
	wifi.StartFallbackMonitor()
	mqtt := NewMQTTBridge("/userdata/mqtt.json", mcu, lidar, audio, lcmMgr)
	mqtt.Start()

	// Initial non-intrusive device info & RTC query
	go func() {
		time.Sleep(800 * time.Millisecond)
		_, _ = mcu.SendCommand(0x40, nil)
		time.Sleep(200 * time.Millisecond)
		_, _ = mcu.SendCommand(0x47, make([]byte, 8))
	}()

	mux := http.NewServeMux()

	// Serve embedded frontend
	subUI, err := fs.Sub(uiFS, "ui")
	if err != nil {
		log.Fatal(err)
	}
	mux.Handle("/", http.FileServer(http.FS(subUI)))

	// Telemetry snapshot
	mux.HandleFunc("/api/telemetry", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, FullState{
			Sys:    readSysStats(),
			MCU:    mcu.Latest(),
			Info:   mcu.Info(),
			Lidar:  lidar.Snapshot(),
			MQTT:   mqtt.Status(),
			LCM:    lcmMgr.Status(),
			Button: buttons.Status(),
			Power:  power.Status(),
			Audio:  audio.Status(),
		})
	})

	// High-level Vacuum Workflow (Kartieren / Saubermachen / Pause / Dock / Stop)
	mux.HandleFunc("/api/robot/map", func(w http.ResponseWriter, r *http.Request) {
		power.WakeAllCores()
		if err := lcmMgr.StartMapping(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/robot/clean", func(w http.ResponseWriter, r *http.Request) {
		power.WakeAllCores()
		if err := lcmMgr.StartCleaning(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/robot/pause", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		_ = lcmMgr.PauseCleaning()
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/robot/resume", func(w http.ResponseWriter, r *http.Request) {
		power.WakeAllCores()
		if err := lcmMgr.ResumeCleaning(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/robot/fan", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		lvl := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("level")))
		err := lcmMgr.SetFanLevel(lvl)
		writeJSON(w, map[string]any{"ok": err == nil, "level": lvl, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/robot/button", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"last_event": buttons.LastEvent()})
	})
	mux.HandleFunc("/api/robot/dock", func(w http.ResponseWriter, r *http.Request) {
		power.WakeAllCores()
		if err := lcmMgr.ReturnToDock(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/robot/stop", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		lcmMgr.StopSLAM()
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/manual/start", func(w http.ResponseWriter, r *http.Request) {
		power.WakeAllCores()
		if err := lcmMgr.StartRemoteControlSLAM(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/manual/drive", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		lin, _ := strconv.ParseFloat(r.URL.Query().Get("lin"), 64)
		ang, _ := strconv.ParseFloat(r.URL.Query().Get("ang"), 64)
		err := lcmMgr.ManualDrive(lin, ang)
		writeJSON(w, map[string]any{"ok": err == nil, "lin": lin, "ang": ang})
	})
	mux.HandleFunc("/api/manual/brushes", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		mainOn := queryInt(r, "main", 0) != 0
		sideOn := queryInt(r, "side", 0) != 0
		err := lcmMgr.SetBrushes(mainOn, sideOn)
		writeJSON(w, map[string]any{"ok": err == nil, "main": mainOn, "side": sideOn})
	})
	mux.HandleFunc("/api/robot/zone_clean", func(w http.ResponseWriter, r *http.Request) {
		power.WakeAllCores()
		var req struct {
			X1 float64 `json:"x1"`
			Y1 float64 `json:"y1"`
			X2 float64 `json:"x2"`
			Y2 float64 `json:"y2"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := lcmMgr.StartZoneClean(req.X1, req.Y1, req.X2, req.Y2); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/zones", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var zs []ZoneRect
			if err := json.NewDecoder(r.Body).Decode(&zs); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			if err := lcmMgr.SaveZones(zs); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "zones": lcmMgr.Zones()})
			return
		}
		writeJSON(w, map[string]any{"zones": lcmMgr.Zones()})
	})

	// LCM / Stock SLAM control & Map
	mux.HandleFunc("/api/lcm/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, lcmMgr.Status())
	})
	mux.HandleFunc("/api/lcm/map", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, lcmMgr.MapSnapshot())
	})
	mux.HandleFunc("/api/lcm/map/save", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		if err := lcmMgr.SaveMapNow(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/lcm/peek", func(w http.ResponseWriter, r *http.Request) {
		ch := r.URL.Query().Get("ch")
		writeJSON(w, map[string]any{"ch": ch, "hex": lcmMgr.PeekChannel(ch)})
	})
	mux.HandleFunc("/api/lcm/slam/start", func(w http.ResponseWriter, r *http.Request) {
		if err := lcmMgr.StartSLAM(); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/lcm/slam/stop", func(w http.ResponseWriter, r *http.Request) {
		lcmMgr.StopSLAM()
		writeJSON(w, map[string]any{"ok": true, "lcm": lcmMgr.Status()})
	})
	mux.HandleFunc("/api/lcm/pub/int8", func(w http.ResponseWriter, r *http.Request) {
		ch := r.URL.Query().Get("ch")
		val := int8(queryInt(r, "val", 0))
		if ch == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "missing ch"})
			return
		}
		err := lcmMgr.PublishInt8(ch, val)
		writeJSON(w, map[string]any{"ok": err == nil, "ch": ch, "val": val})
	})
	mux.HandleFunc("/api/lcm/pub/f32", func(w http.ResponseWriter, r *http.Request) {
		ch := r.URL.Query().Get("ch")
		raw := r.URL.Query().Get("vals")
		if ch == "" || raw == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "missing ch or vals"})
			return
		}
		var vals []float32
		for _, part := range strings.Split(raw, ",") {
			if f, err := strconv.ParseFloat(strings.TrimSpace(part), 32); err == nil {
				vals = append(vals, float32(f))
			}
		}
		err := lcmMgr.PublishFloat32Array(ch, vals)
		writeJSON(w, map[string]any{"ok": err == nil, "ch": ch, "vals": vals})
	})

	// Wi-Fi settings (wpa_cli)
	mux.HandleFunc("/api/wifi/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, wifi.Status())
	})
	mux.HandleFunc("/api/wifi/scan", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		nets, err := wifi.Scan()
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "networks": nets})
	})
	mux.HandleFunc("/api/wifi/add", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		if r.Method != http.MethodPost {
			writeJSON(w, map[string]any{"ok": false, "error": "POST required"})
			return
		}
		var req struct {
			SSID       string `json:"ssid"`
			Password   string `json:"password"`
			ConnectNow bool   `json:"connect_now"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := wifi.AddNetwork(req.SSID, req.Password, req.ConnectNow); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "status": wifi.Status()})
	})
	mux.HandleFunc("/api/wifi/select", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		id := queryInt(r, "id", -1)
		if id < 0 {
			writeJSON(w, map[string]any{"ok": false, "error": "invalid id"})
			return
		}
		_ = wifi.SelectNetwork(id)
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("/api/wifi/remove", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		id := queryInt(r, "id", -1)
		if id < 0 {
			writeJSON(w, map[string]any{"ok": false, "error": "invalid id"})
			return
		}
		if err := wifi.RemoveNetwork(id); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "status": wifi.Status()})
	})
	mux.HandleFunc("/api/wifi/exit_ap", func(w http.ResponseWriter, r *http.Request) {
		power.Touch()
		go func() {
			time.Sleep(300 * time.Millisecond)
			_ = wifi.ExitAPMode()
		}()
		writeJSON(w, map[string]any{"ok": true})
	})

	// MQTT / Home Assistant config (password is masked on GET; empty password on POST preserves existing)
	mux.HandleFunc("/api/mqtt/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var req struct {
				MQTTConfig
				ClearPassword bool `json:"clear_password"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			cur := mqtt.Config()
			if req.Password == "" && !req.ClearPassword {
				req.Password = cur.Password
			}
			if err := mqtt.SaveConfig(req.MQTTConfig); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			masked := mqtt.Config()
			hasPass := masked.Password != ""
			masked.Password = ""
			writeJSON(w, map[string]any{"ok": true, "config": masked, "has_password": hasPass, "status": mqtt.Status()})
			return
		}
		masked := mqtt.Config()
		hasPass := masked.Password != ""
		masked.Password = ""
		writeJSON(w, map[string]any{"config": masked, "has_password": hasPass, "status": mqtt.Status()})
	})

	// Real-time Server-Sent Events (5 Hz telemetry + live Lidar)
	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				if lidar.IsRunning() {
					lidar.Touch()
				}
				st := FullState{
					Sys:    readSysStats(),
					MCU:    mcu.Latest(),
					Info:   mcu.Info(),
					Lidar:  lidar.Snapshot(),
					MQTT:   mqtt.Status(),
					LCM:    lcmMgr.Status(),
					Button: buttons.Status(),
					Power:  power.Status(),
					Audio:  audio.Status(),
				}
				b, err := json.Marshal(st)
				if err != nil {
					continue
				}
				_, err = fmt.Fprintf(w, "data: %s\n\n", b)
				if err != nil {
					return
				}
				flusher.Flush()
			}
		}
	})

	// Lidar endpoints
	mux.HandleFunc("/api/lidar/scan", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, lidar.SingleScan())
	})
	mux.HandleFunc("/api/lidar/start", func(w http.ResponseWriter, r *http.Request) {
		lidar.StartLive()
		writeJSON(w, map[string]any{"ok": true, "running": true})
	})
	mux.HandleFunc("/api/lidar/stop", func(w http.ResponseWriter, r *http.Request) {
		lidar.StopLive()
		writeJSON(w, map[string]any{"ok": true, "running": false})
	})

	// Audio endpoints
	mux.HandleFunc("/api/audio/list", func(w http.ResponseWriter, r *http.Request) {
		st := audio.Status()
		writeJSON(w, map[string]any{
			"files":         audio.List(),
			"custom_files":  audio.ListCustom(),
			"voice_enabled": st.VoiceEnabled,
			"volume":        st.Volume,
		})
	})
	mux.HandleFunc("/api/audio/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var req struct {
				VoiceEnabled *bool `json:"voice_enabled"`
				Volume       *int  `json:"volume"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			st, err := audio.SetConfig(req.VoiceEnabled, req.Volume)
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "audio": st})
			return
		}
		writeJSON(w, audio.Status())
	})
	mux.HandleFunc("/api/audio/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, map[string]any{"ok": false, "error": "POST required"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes+65536)
		if err := r.ParseMultipartForm(maxUploadBytes + 32768); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "Datei zu groß (max. 3 MB)"})
			return
		}
		file, hdr, err := r.FormFile("file")
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "keine Datei gewählt"})
			return
		}
		defer file.Close()
		data, err := io.ReadAll(io.LimitReader(file, maxUploadBytes+1))
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		saved, err := audio.SaveCustom(hdr.Filename, data)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "file": saved, "custom_files": audio.ListCustom()})
	})
	mux.HandleFunc("/api/audio/delete", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			File string `json:"file"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := audio.DeleteCustom(req.File); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "custom_files": audio.ListCustom()})
	})
	mux.HandleFunc("/api/audio/play", func(w http.ResponseWriter, r *http.Request) {
		fname := r.URL.Query().Get("file")
		vol := queryInt(r, "vol", -1)
		if err := audio.Play(fname, vol); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "playing": fname, "vol": vol})
	})
	mux.HandleFunc("/api/audio/stop", func(w http.ResponseWriter, r *http.Request) {
		audio.Stop()
		writeJSON(w, map[string]any{"ok": true})
	})

	// MCU endpoints
	mux.HandleFunc("/api/mcu/info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = mcu.SendCommand(0x40, nil)
		time.Sleep(150 * time.Millisecond)
		_, _ = mcu.SendCommand(0x47, make([]byte, 8))
		time.Sleep(150 * time.Millisecond)
		writeJSON(w, mcu.Info())
	})
	mux.HandleFunc("/api/mcu/led", func(w http.ResponseWriter, r *http.Request) {
		t := byte(queryInt(r, "t", 1))
		b1 := byte(queryInt(r, "b1", queryInt(r, "m", 1)))
		b2 := byte(queryInt(r, "b2", queryInt(r, "c", 1)))
		cs, err := mcu.SendCommand(0x46, []byte{t, b1, b2, 0x00})
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "t": t, "b1": b1, "b2": b2, "csum": cs})
	})
	mux.HandleFunc("/api/mcu/wheels", func(w http.ResponseWriter, r *http.Request) {
		l := int8(queryInt(r, "l", 0))
		rv := int8(queryInt(r, "r", 0))
		fl := byte(queryInt(r, "f", 0))
		cs, err := mcu.SendCommand(0x42, []byte{byte(l), byte(rv), fl})
		writeJSON(w, map[string]any{"ok": err == nil, "l": l, "r": rv, "csum": cs})
	})
	mux.HandleFunc("/api/mcu/vacuum", func(w http.ResponseWriter, r *http.Request) {
		spd := byte(queryInt(r, "speed", 0))
		mode := byte(queryInt(r, "mode", 0))
		cs, err := mcu.SendCommand(0x43, []byte{spd, mode})
		writeJSON(w, map[string]any{"ok": err == nil, "speed": spd, "csum": cs})
	})
	mux.HandleFunc("/api/mcu/brushes", func(w http.ResponseWriter, r *http.Request) {
		side := byte(queryInt(r, "side", 0))
		mainB := byte(queryInt(r, "main", 0))
		_, err1 := mcu.SendCommand(0x44, []byte{side, 0x00})
		_, err2 := mcu.SendCommand(0x45, []byte{mainB, 0x00})
		writeJSON(w, map[string]any{"ok": err1 == nil && err2 == nil, "side": side, "main": mainB})
	})
	mux.HandleFunc("/api/mcu/stop", func(w http.ResponseWriter, r *http.Request) {
		mcu.StopAllActuators()
		lidar.StopLive()
		audio.Stop()
		writeJSON(w, map[string]any{"ok": true})
	})

	handler := securityMiddleware(mux)
	newSrv := func(addr string) *http.Server {
		return &http.Server{
			Addr:              addr,
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
	}

	// Listen on :80 in background (best effort) and :8080 as primary
	go func() {
		if err := newSrv(":80").ListenAndServe(); err != nil {
			log.Printf("Port 80 unavailable (%v), continuing on :8080", err)
		}
	}()
	log.Println("s7d listening on :80 and :8080")
	log.Fatal(newSrv(":8080").ListenAndServe())
}
