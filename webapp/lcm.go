package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"sort"
	"sync"
	"time"
)

const (
	lcmGroupAddr = "239.255.76.67:7666"
	lcmMagicLC02 = 0x4c433032 // "LC02" short packet
	lcmMagicLC03 = 0x4c433033 // "LC03" fragmented packet

	// Verified LCM message hashes from live Qihoo 360 S7 binaries & bus
	lcmHashInt8              uint64 = 0x21d34305fdbb4415
	lcmHashTwist             uint64 = 0xc52a118464e2bc0f
	lcmHashFloat32MultiArray uint64 = 0xa8a3acc07d7dae39
	lcmHashPeripheral        uint64 = 0xe69ce63d6d657a1f

	// Extracted from nav_node SetCleanMode
	CleanModeGlobalStart      int8 = 11
	CleanModeGlobalPause      int8 = 12
	CleanModeGlobalContinue   int8 = 13
	CleanModeGlobalMapRebuild int8 = 14
	CleanModeAreaStart        int8 = 21
	CleanModeAreaPause        int8 = 22
	CleanModeLocalStart       int8 = 31
	CleanModeLocalPause       int8 = 32
	CleanModeBackChargeStart    int8 = 41
	CleanModeBackChargePause    int8 = 42
	CleanModeLowPowerBackCharge int8 = 43
	lowBatteryReturnThreshold        = 20 // % battery in basic_sensor
)

type LCMChannelStat struct {
	Name       string `json:"name"`
	Count      uint64 `json:"count"`
	LastLen    int    `json:"last_len"`
	LastHash   string `json:"last_hash"`
	LastSeenMs int64  `json:"last_seen_ms"`
}

type LCMStatus struct {
	Listening   bool             `json:"listening"`
	SLAMRunning bool             `json:"slam_running"`
	RobRunning  bool             `json:"rob_running"`
	NavRunning  bool             `json:"nav_running"`
	Mode           string           `json:"mode"`
	FanLevel       string           `json:"fan_level"`
	SlamBatteryPct int              `json:"slam_battery_pct"`
	TotalMsgs   uint64           `json:"total_msgs"`
	Channels    []LCMChannelStat `json:"channels"`
	HasMap      bool             `json:"has_map"`
	MapWidth    int              `json:"map_w"`
	MapHeight   int              `json:"map_h"`
	MapRes      float32          `json:"map_res"`
	PoseX       float64          `json:"pose_x"`
	PoseY       float64          `json:"pose_y"`
	PoseYaw     float64          `json:"pose_yaw"`
	HasPose     bool             `json:"has_pose"`
	HasDock     bool             `json:"has_dock"`
	DockX       float64          `json:"dock_x"`
	DockY       float64          `json:"dock_y"`
	TrailCount  int              `json:"trail_count"`
	LastError   string           `json:"last_error"`
	LastPubInfo string           `json:"last_pub"`
}

type SLAMMapSnapshot struct {
	Valid      bool         `json:"valid"`
	Channel    string       `json:"channel"`
	Width      int          `json:"width"`
	Height     int          `json:"height"`
	Resolution float32      `json:"resolution"`
	OriginX    float64      `json:"origin_x"`
	OriginY    float64      `json:"origin_y"`
	PoseX      float64      `json:"pose_x"`
	PoseY      float64      `json:"pose_y"`
	PoseYaw    float64      `json:"pose_yaw"`
	HasPose    bool         `json:"has_pose"`
	HasDock    bool         `json:"has_dock"`
	DockX      float64      `json:"dock_x"`
	DockY      float64      `json:"dock_y"`
	Trail      [][2]float32 `json:"trail"`
	UpdatedMs  int64        `json:"updated_ms"`
	DataB64    string       `json:"data_b64"`
}

type fragAssembly struct {
	channel   string
	msgSize   int
	numFrags  int
	gotFrags  int
	buf       []byte
	createdAt time.Time
}

type LCMManager struct {
	mcu    *MCUManager
	lidar  *LidarManager
	audio  *AudioManager
	onWake func()

	mu          sync.RWMutex
	listening   bool
	lastErr     string
	lastPub        string
	mode           string
	lastActiveMode string
	fanLevel       string
	totalMsgs   uint64
	channels    map[string]*LCMChannelStat
	lastHeadHex map[string]string
	txSeq       uint32
	txConn      *net.UDPConn
	robCmd      *exec.Cmd
	slamCmd     *exec.Cmd
	navCmd      *exec.Cmd
	slamRunning bool
	robRunning  bool
	navRunning  bool

	// Decoded live SLAM map & pose
	mapValid   bool
	mapChan    string
	mapW       int
	mapH       int
	mapRes     float32
	mapOriginX float64
	mapOriginY float64
	mapData    []byte
	mapUpdMs   int64

	hasPose bool
	poseX   float64
	poseY   float64
	poseYaw float64

	hasDock bool
	dockX   float64
	dockY   float64

	trail [][2]float32

	slamBatteryPct int
	lowBatHits     int
	zones          []ZoneRect

	curVac       int8
	curMainBrush int8
	curSideBrush int8
}

type ZoneRect struct {
	ID    string  `json:"id"`
	Type  string  `json:"type"` // "clean", "nogo", or "room"
	Name  string  `json:"name,omitempty"`
	Color string  `json:"color,omitempty"`
	X1    float64 `json:"x1"`
	Y1    float64 `json:"y1"`
	X2    float64 `json:"x2"`
	Y2    float64 `json:"y2"`
}

func NewLCMManager(mcu *MCUManager, lidar *LidarManager) *LCMManager {
	m := &LCMManager{
		mcu:         mcu,
		lidar:       lidar,
		mode:        "idle",
		fanLevel:    "standard",
		channels:    make(map[string]*LCMChannelStat),
		lastHeadHex: make(map[string]string),
		zones:       []ZoneRect{},
	}
	m.loadZones()
	m.loadLastMap()
	return m
}

func (l *LCMManager) loadLastMap() {
	raw, err := os.ReadFile("/userdata/last_map.json")
	if err != nil {
		return
	}
	var snap SLAMMapSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil || !snap.Valid || snap.DataB64 == "" {
		return
	}
	grid, err := base64.StdEncoding.DecodeString(snap.DataB64)
	if err != nil || len(grid) != snap.Width*snap.Height {
		return
	}
	l.mu.Lock()
	l.mapValid = true
	l.mapChan = snap.Channel
	l.mapW = snap.Width
	l.mapH = snap.Height
	l.mapRes = snap.Resolution
	l.mapOriginX = snap.OriginX
	l.mapOriginY = snap.OriginY
	l.mapData = grid
	l.mapUpdMs = snap.UpdatedMs
	if snap.HasDock {
		l.hasDock = true
		l.dockX = snap.DockX
		l.dockY = snap.DockY
	}
	l.mu.Unlock()
}

func (l *LCMManager) SaveMapNow() error {
	// Ask slam_1_0 to persist /userdata/slam/slamdata.v20180803 (FINISH_ONCE_CLEAN = 1000)
	l.mu.RLock()
	running := l.slamRunning
	l.mu.RUnlock()
	if running {
		_ = l.PublishFloat32Array("slam_cmd", []float32{1000})
	}
	snap := l.MapSnapshot()
	if !snap.Valid {
		return fmt.Errorf("noch keine Karte vorhanden")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return os.WriteFile("/userdata/last_map.json", raw, 0644)
}

func (l *LCMManager) loadZones() {
	raw, err := os.ReadFile("/userdata/zones.json")
	if err != nil {
		return
	}
	var zs []ZoneRect
	if err := json.Unmarshal(raw, &zs); err == nil {
		l.mu.Lock()
		l.zones = zs
		l.mu.Unlock()
	}
}

func (l *LCMManager) Zones() []ZoneRect {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]ZoneRect, len(l.zones))
	copy(out, l.zones)
	return out
}

func (l *LCMManager) SaveZones(zs []ZoneRect) error {
	raw, err := json.MarshalIndent(zs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile("/userdata/zones.json", raw, 0600); err != nil {
		return err
	}
	l.mu.Lock()
	l.zones = zs
	l.mu.Unlock()
	return nil
}

func isLocalHostIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if in, ok := a.(*net.IPNet); ok && in.IP.Equal(ip) {
			return true
		}
	}
	return false
}

func ensureLoopbackMulticast() {
	_ = exec.Command("ifconfig", "lo", "multicast").Run()
	if err := exec.Command("ip", "route", "replace", "224.0.0.0/4", "dev", "lo").Run(); err != nil {
		_ = exec.Command("route", "add", "-net", "224.0.0.0", "netmask", "240.0.0.0", "dev", "lo").Run()
	}
	_ = os.WriteFile("/proc/sys/net/core/rmem_max", []byte("1024000"), 0644)
	_ = os.WriteFile("/proc/sys/net/core/rmem_default", []byte("1024000"), 0644)
}

func (l *LCMManager) Start() {
	ensureLoopbackMulticast()
	go l.listenLoop()
}

func (l *LCMManager) listenLoop() {
	gaddr, err := net.ResolveUDPAddr("udp4", lcmGroupAddr)
	if err != nil {
		l.setErr(err.Error())
		return
	}
	loIface, _ := net.InterfaceByName("lo")

	for {
		conn, err := net.ListenMulticastUDP("udp4", loIface, gaddr)
		if err != nil {
			l.setErr(fmt.Sprintf("multicast listen: %v", err))
			time.Sleep(2 * time.Second)
			continue
		}
		_ = conn.SetReadBuffer(1024 * 1024)
		l.mu.Lock()
		l.listening = true
		l.lastErr = ""
		l.mu.Unlock()
		log.Printf("LCM listening on udpm://%s (lo)", lcmGroupAddr)

		buf := make([]byte, 65536)
		frags := make(map[uint32]*fragAssembly)

		for {
			n, src, err := conn.ReadFromUDP(buf)
			if err != nil {
				l.setErr(err.Error())
				_ = conn.Close()
				break
			}
			if src != nil && !isLocalHostIP(src.IP) {
				// Reject spoofed UDP packets arriving from external LAN peers on 0.0.0.0:7666
				continue
			}
			if n < 8 {
				continue
			}
			magic := binary.BigEndian.Uint32(buf[0:4])
			seq := binary.BigEndian.Uint32(buf[4:8])

			switch magic {
			case lcmMagicLC02:
				rest := buf[8:n]
				nul := bytes.IndexByte(rest, 0)
				if nul <= 0 || nul+1 > len(rest) {
					continue
				}
				ch := string(rest[:nul])
				payload := rest[nul+1:]
				l.onMessage(ch, payload)

			case lcmMagicLC03:
				if n < 20 {
					continue
				}
				msgSize := int(binary.BigEndian.Uint32(buf[8:12]))
				fragOff := int(binary.BigEndian.Uint32(buf[12:16]))
				fragNo := int(binary.BigEndian.Uint16(buf[16:18]))
				numFrags := int(binary.BigEndian.Uint16(buf[18:20]))
				if msgSize <= 0 || msgSize > 4*1024*1024 || numFrags <= 0 || fragNo >= numFrags {
					continue
				}
				data := buf[20:n]
				fa, ok := frags[seq]
				if !ok {
					if len(frags) > 32 {
						now := time.Now()
						for k, v := range frags {
							if now.Sub(v.createdAt) > 2*time.Second {
								delete(frags, k)
							}
						}
					}
					fa = &fragAssembly{
						msgSize:   msgSize,
						numFrags:  numFrags,
						buf:       make([]byte, msgSize),
						createdAt: time.Now(),
					}
					frags[seq] = fa
				}
				if fragNo == 0 {
					nul := bytes.IndexByte(data, 0)
					if nul <= 0 {
						continue
					}
					fa.channel = string(data[:nul])
					data = data[nul+1:]
				}
				if fragOff >= 0 && fragOff+len(data) <= len(fa.buf) {
					copy(fa.buf[fragOff:], data)
					fa.gotFrags++
				}
				if fa.gotFrags >= fa.numFrags && fa.channel != "" {
					l.onMessage(fa.channel, fa.buf)
					delete(frags, seq)
				}
			}
		}
		l.mu.Lock()
		l.listening = false
		l.mu.Unlock()
		time.Sleep(time.Second)
	}
}

func readFloat64BE(b []byte, off int) float64 {
	return math.Float64frombits(binary.BigEndian.Uint64(b[off : off+8]))
}

func readFloat32BE(b []byte, off int) float32 {
	return math.Float32frombits(binary.BigEndian.Uint32(b[off : off+4]))
}

// decodePoseStamped parses the 122B Marker/Pose packet (0x43a69ed7afc061e5 on robot_pose / lidar_pose)
// where Pose (7*float32_be: x,y,z,qx,qy,qz,qw) starts at byte 53, with fallback to trailing 56B float64 Pose.
func decodePoseStamped(payload []byte) (x, y, yaw float64, ok bool) {
	if len(payload) >= 81 && binary.BigEndian.Uint64(payload[:8]) == 0x43a69ed7afc061e5 {
		px := float64(readFloat32BE(payload, 53))
		py := float64(readFloat32BE(payload, 57))
		qx := float64(readFloat32BE(payload, 65))
		qy := float64(readFloat32BE(payload, 69))
		qz := float64(readFloat32BE(payload, 73))
		qw := float64(readFloat32BE(payload, 77))
		qnorm := qx*qx + qy*qy + qz*qz + qw*qw
		if !math.IsNaN(px) && !math.IsNaN(py) && math.Abs(px) < 500 && math.Abs(py) < 500 && qnorm > 0.5 && qnorm < 1.5 {
			yaw = math.Atan2(2.0*(qw*qz+qx*qy), 1.0-2.0*(qy*qy+qz*qz))
			return px, py, yaw, true
		}
	}
	if len(payload) < 8+56 {
		return 0, 0, 0, false
	}
	off := len(payload) - 56
	px := readFloat64BE(payload, off)
	py := readFloat64BE(payload, off+8)
	pz := readFloat64BE(payload, off+16)
	qx := readFloat64BE(payload, off+24)
	qy := readFloat64BE(payload, off+32)
	qz := readFloat64BE(payload, off+40)
	qw := readFloat64BE(payload, off+48)

	qnorm := qx*qx + qy*qy + qz*qz + qw*qw
	if !math.IsNaN(px) && !math.IsNaN(py) && math.Abs(px) < 500 && math.Abs(py) < 500 && math.Abs(pz) < 50 && qnorm > 0.5 && qnorm < 1.5 {
		yaw = math.Atan2(2.0*(qw*qz+qx*qy), 1.0-2.0*(qy*qy+qz*qz))
		return px, py, yaw, true
	}
	return 0, 0, 0, false
}

// decodeOccupancyGrid parses lcm_nav_msgs::OccupancyGrid:
// 8B hash + Header + MapMetaData (stamp, float32 res, int32 w, int32 h, Pose origin 56B) + int32 data_len + int8[data_len]
func decodeOccupancyGrid(payload []byte) (w, h int, res float32, ox, oy float64, grid []byte, ok bool) {
	if len(payload) < 96 {
		return 0, 0, 0, 0, 0, nil, false
	}
	// Search header area (offsets 8..120) for (res, w, h) where 0.005 <= res <= 0.5, 10 <= w,h <= 4096,
	// and right after 56B origin Pose (at off+12+56) sits int32 data_len == w*h matching remaining payload.
	limit := len(payload) - 72
	if limit > 160 {
		limit = 160
	}
	for off := 8; off <= limit; off++ {
		r := readFloat32BE(payload, off)
		if math.IsNaN(float64(r)) || r < 0.005 || r > 0.5 {
			continue
		}
		ww := int(binary.BigEndian.Uint32(payload[off+4 : off+8]))
		hh := int(binary.BigEndian.Uint32(payload[off+8 : off+12]))
		if ww < 8 || ww > 4096 || hh < 8 || hh > 4096 {
			continue
		}
		cells := ww * hh
		// Standard ROS-LCM: off+12 .. off+68 is Pose (56B), off+68 .. off+72 is int32 data_len
		// Some builds put data_len before or omit header seq; check off+68 first
		for _, dlOff := range []int{off + 68, off + 40} {
			if dlOff+4+cells <= len(payload) {
				dl := int(binary.BigEndian.Uint32(payload[dlOff : dlOff+4]))
				if dl == cells {
					var origX, origY float64
					if dlOff == off+68 {
						origX = readFloat64BE(payload, off+12)
						origY = readFloat64BE(payload, off+20)
					} else {
						origX = float64(readFloat32BE(payload, off+12))
						origY = float64(readFloat32BE(payload, off+16))
					}
					cp := make([]byte, cells)
					copy(cp, payload[dlOff+4:dlOff+4+cells])
					return ww, hh, r, origX, origY, cp, true
				}
			}
		}
	}
	return 0, 0, 0, 0, 0, nil, false
}

// decodeMarkerFirstPoint extracts point[0] (x,y) from lcm_visualization_msgs::Marker (0x43a69ed7afc061e5)
// used by charger_map_global and robot_path where num_points is at offset 109 and points start at 113.
func decodeMarkerFirstPoint(payload []byte) (x, y float64, ok bool) {
	if len(payload) < 125 || binary.BigEndian.Uint64(payload[:8]) != 0x43a69ed7afc061e5 {
		return 0, 0, false
	}
	cnt := int(binary.BigEndian.Uint32(payload[109:113]))
	if cnt < 1 || cnt > 4096 || 113+12 > len(payload) {
		return 0, 0, false
	}
	px := float64(readFloat32BE(payload, 113))
	py := float64(readFloat32BE(payload, 117))
	if math.IsNaN(px) || math.IsNaN(py) || math.Abs(px) > 500 || math.Abs(py) > 500 {
		return 0, 0, false
	}
	return px, py, true
}

func (l *LCMManager) onMessage(ch string, payload []byte) {
	now := time.Now().UnixMilli()
	var hashStr string
	if len(payload) >= 8 {
		hashStr = fmt.Sprintf("0x%016x", binary.BigEndian.Uint64(payload[:8]))
	}
	headLen := len(payload)
	if headLen > 128 {
		headLen = 128
	}
	headHex := hex.EncodeToString(payload[:headLen])

	var gotPose bool
	var px, py, pyaw float64
	if ch == "robot_pose" || ch == "app_rob_pose" || ch == "lidar_pose" {
		px, py, pyaw, gotPose = decodePoseStamped(payload)
	}

	var gotDock bool
	var dx, dy float64
	if ch == "charger_map_global" {
		dx, dy, gotDock = decodeMarkerFirstPoint(payload)
	}

	var gotBasicPct bool
	var basicPct int = -1
	if ch == "basic_sensor" && len(payload) == 138 && binary.BigEndian.Uint64(payload[:8]) == 0xdee061a87d38a0a7 {
		gotBasicPct = true
		// Live battery percentage (0..100%) published by robControl as float32_be at byte offset 89
		fp := float64(readFloat32BE(payload, 89))
		if !math.IsNaN(fp) && fp >= 0.0 && fp <= 100.0 {
			basicPct = int(math.Round(fp))
		}
	}

	// Detect slam_cmd 1710 (BACK_CHARGE_SUCCESS) when autonomous clean/dock finishes
	var backChargeDone bool
	if ch == "slam_cmd" && len(payload) >= 16 && binary.BigEndian.Uint64(payload[:8]) == lcmHashFloat32MultiArray {
		cmd0 := readFloat32BE(payload, 12)
		if math.Abs(float64(cmd0)-1710.0) < 0.5 {
			backChargeDone = true
		}
	}

	var gotMap bool
	var mw, mh int
	var mres float32
	var mox, moy float64
	var mdata []byte
	if ch == "slam_map" || ch == "hd_map" || ch == "inc_map" {
		mw, mh, mres, mox, moy, mdata, gotMap = decodeOccupancyGrid(payload)
	}

	l.mu.Lock()
	l.totalMsgs++
	st, ok := l.channels[ch]
	if !ok {
		st = &LCMChannelStat{Name: ch}
		l.channels[ch] = st
	}
	st.Count++
	st.LastLen = len(payload)
	st.LastHash = hashStr
	st.LastSeenMs = now
	l.lastHeadHex[ch] = headHex

	if gotPose && (ch == "robot_pose" || ch == "app_rob_pose" || !l.hasPose) {
		// Derive heading from movement vector if marker quaternion is identity (0 yaw)
		if l.hasPose && pyaw == 0 {
			ddx := px - l.poseX
			ddy := py - l.poseY
			if ddx*ddx+ddy*ddy > 0.0009 { // moved > 3 cm
				pyaw = math.Atan2(ddy, ddx)
			} else {
				pyaw = l.poseYaw
			}
		}
		l.hasPose = true
		l.poseX = px
		l.poseY = py
		l.poseYaw = pyaw

		// Append to cleaning trail if moved >= 4 cm from last breadcrumb
		if len(l.trail) == 0 {
			l.trail = append(l.trail, [2]float32{float32(px), float32(py)})
		} else {
			last := l.trail[len(l.trail)-1]
			tdx := float64(last[0]) - px
			tdy := float64(last[1]) - py
			if tdx*tdx+tdy*tdy >= 0.0016 { // 4 cm
				if len(l.trail) >= 8000 {
					l.trail = l.trail[1:]
				}
				l.trail = append(l.trail, [2]float32{float32(px), float32(py)})
			}
		}
	}
	if gotDock {
		l.hasDock = true
		l.dockX = dx
		l.dockY = dy
	}
	if gotMap {
		// Prefer slam_map over inc_map if slam_map is arriving
		if ch == "slam_map" || ch == "hd_map" || !l.mapValid || l.mapChan == "inc_map" {
			l.mapValid = true
			l.mapChan = ch
			l.mapW = mw
			l.mapH = mh
			l.mapRes = mres
			l.mapOriginX = mox
			l.mapOriginY = moy
			l.mapData = mdata
			l.mapUpdMs = now
		}
	}

	var triggerLowBatDock bool
	if gotBasicPct && basicPct >= 0 {
		l.slamBatteryPct = basicPct
		if (l.mode == "cleaning" || l.mode == "mapping") && basicPct > 0 && basicPct <= lowBatteryReturnThreshold {
			l.lowBatHits++
			if l.lowBatHits >= 50 { // ~2.5s sustained <= 20% at 20 Hz
				l.lowBatHits = 0
				l.mode = "docking"
				triggerLowBatDock = true
			}
		} else if basicPct > lowBatteryReturnThreshold {
			l.lowBatHits = 0
		}
	}
	shouldAutoFinish := backChargeDone && (l.mode == "mapping" || l.mode == "cleaning" || l.mode == "docking")
	l.mu.Unlock()

	if triggerLowBatDock {
		log.Printf("Low battery (%d%% <= %d%%) -> triggering Low Power Back Charge (clean_mode=43)", basicPct, lowBatteryReturnThreshold)
		l.announce("Q011.mp3") // "Niedriger Batteriestand. Ich fahre zur Ladestation."
		_ = l.PublishPeripheral(0, 0, 0)
		_ = l.PublishInt8("clean_mode", CleanModeLowPowerBackCharge)
	}

	if shouldAutoFinish {
		log.Printf("BACK_CHARGE_SUCCESS (1710) received -> saving map and entering Eco standby")
		l.announce("Q012.mp3") // "Beginn des Ladevorgangs."
		go func() {
			time.Sleep(1500 * time.Millisecond)
			l.StopSLAM()
		}()
	}
}

func (l *LCMManager) announce(filename string) {
	if l.audio != nil {
		l.audio.Announce(filename)
	}
}

func (l *LCMManager) PeekChannel(ch string) string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.lastHeadHex[ch]
}

func (l *LCMManager) MapSnapshot() SLAMMapSnapshot {
	l.mu.RLock()
	defer l.mu.RUnlock()
	snap := SLAMMapSnapshot{
		Valid:      l.mapValid,
		Channel:    l.mapChan,
		Width:      l.mapW,
		Height:     l.mapH,
		Resolution: l.mapRes,
		OriginX:    l.mapOriginX,
		OriginY:    l.mapOriginY,
		PoseX:      l.poseX,
		PoseY:      l.poseY,
		PoseYaw:    l.poseYaw,
		HasPose:    l.hasPose,
		HasDock:    l.hasDock,
		DockX:      l.dockX,
		DockY:      l.dockY,
		UpdatedMs:  l.mapUpdMs,
	}
	if len(l.trail) > 0 {
		snap.Trail = make([][2]float32, len(l.trail))
		copy(snap.Trail, l.trail)
	}
	if l.mapValid && len(l.mapData) > 0 {
		snap.DataB64 = base64.StdEncoding.EncodeToString(l.mapData)
	}
	return snap
}

func (l *LCMManager) setErr(s string) {
	l.mu.Lock()
	l.lastErr = s
	l.mu.Unlock()
}

func (l *LCMManager) Publish(channel string, payload []byte) error {
	l.mu.Lock()
	if l.txConn == nil {
		raddr, err := net.ResolveUDPAddr("udp4", lcmGroupAddr)
		if err != nil {
			l.mu.Unlock()
			return err
		}
		laddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}
		c, err := net.DialUDP("udp4", laddr, raddr)
		if err != nil {
			l.mu.Unlock()
			return err
		}
		l.txConn = c
	}
	l.txSeq++
	seq := l.txSeq
	conn := l.txConn
	l.lastPub = fmt.Sprintf("%s (%dB)", channel, len(payload))
	l.mu.Unlock()

	pkt := make([]byte, 8+len(channel)+1+len(payload))
	binary.BigEndian.PutUint32(pkt[0:4], lcmMagicLC02)
	binary.BigEndian.PutUint32(pkt[4:8], seq)
	copy(pkt[8:], channel)
	pkt[8+len(channel)] = 0
	copy(pkt[8+len(channel)+1:], payload)

	_, err := conn.Write(pkt)
	return err
}

func (l *LCMManager) PublishInt8(channel string, val int8) error {
	var p [9]byte
	binary.BigEndian.PutUint64(p[0:8], lcmHashInt8)
	p[8] = byte(val)
	return l.Publish(channel, p[:])
}

func (l *LCMManager) PublishFloat32Array(channel string, vals []float32) error {
	p := make([]byte, 8+4+len(vals)*4)
	binary.BigEndian.PutUint64(p[0:8], lcmHashFloat32MultiArray)
	binary.BigEndian.PutUint32(p[8:12], uint32(len(vals)))
	for i, v := range vals {
		binary.BigEndian.PutUint32(p[12+i*4:16+i*4], math.Float32bits(v))
	}
	return l.Publish(channel, p)
}

func (l *LCMManager) PublishTwist(linX, angZ float64) error {
	var p [32]byte
	binary.BigEndian.PutUint64(p[0:8], lcmHashTwist)
	binary.BigEndian.PutUint32(p[8:12], math.Float32bits(float32(linX)))
	binary.BigEndian.PutUint32(p[28:32], math.Float32bits(float32(angZ)))
	return l.Publish("ctrl_vel", p[:])
}

// PublishPeripheral publishes lcm_sensor_msgs::Peripheral (60B) on peri_ctrl.
// Pass -1 for any actuator (vac, mainBrush, sideBrush) to preserve its last commanded 0..100 value
// (robControl treats actuator speeds as unsigned 0..100, so sending 0xff/255 triggers an MCU error).
func (l *LCMManager) PublishPeripheral(vac, mainBrush, sideBrush int8) error {
	l.mu.Lock()
	if vac >= 0 {
		l.curVac = vac
	}
	if mainBrush >= 0 {
		l.curMainBrush = mainBrush
	}
	if sideBrush >= 0 {
		l.curSideBrush = sideBrush
	}
	v, mb, sb := l.curVac, l.curMainBrush, l.curSideBrush
	l.mu.Unlock()

	var p [60]byte
	binary.BigEndian.PutUint64(p[0:8], lcmHashPeripheral)
	// Header: seq(4)=0, stamp.sec(8)=0, stamp.nsec(8)=0, frame_id_len(4)=1, frame_id(1)=0x00 -> 25B (offsets 8..33)
	binary.BigEndian.PutUint32(p[28:32], 1)
	// Offsets 33..43 (struct #56..#65): actuators (#57..#59) take 0..100; LED (#60..#62) uses -1 (0xff)
	// for "unchanged". Control flags (#63..#65 and #80..#84, e.g. #80 = updateSTM32FW) MUST stay 0!
	p[34] = byte(sb) // struct #57 (0x39) = side brush (0..100)
	p[35] = byte(mb) // struct #58 (0x3a) = main brush (0..100)
	p[36] = byte(v)  // struct #59 (0x3b) = vacuum (0..100)
	p[37] = 0xff     // struct #60 = LED type unchanged
	p[38] = 0xff     // struct #61 = LED color unchanged
	p[39] = 0xff     // struct #62 = LED mode unchanged
	return l.Publish("peri_ctrl", p[:])
}

func (l *LCMManager) PublishPeripheralVacuum(spd int8) error {
	return l.PublishPeripheral(spd, -1, -1)
}

// StartRemoteControlSLAM starts robControl + slam_1_0 (without nav_node, so nav_node doesn't
// fight manual ctrl_vel with 20 Hz zero-velocity stop commands) in remote-control SLAM mode (1801 + 1230).
func (l *LCMManager) StartRemoteControlSLAM() error {
	l.mu.RLock()
	needCore := !l.robRunning || !l.slamRunning
	nav := l.navCmd
	l.mu.RUnlock()

	if needCore {
		if err := l.StartSLAM(); err != nil {
			return err
		}
		time.Sleep(2000 * time.Millisecond)
		l.mu.RLock()
		nav = l.navCmd
		l.mu.RUnlock()
	}

	// Stop nav_node so it doesn't publish 20Hz [0,0] ctrl_vel overrides during manual driving
	if nav != nil && nav.Process != nil {
		_ = nav.Process.Kill()
	}
	l.mu.Lock()
	l.navCmd = nil
	l.navRunning = false
	l.mu.Unlock()

	_ = l.PublishFloat32Array("slam_cmd", []float32{1801})
	time.Sleep(200 * time.Millisecond)
	_ = l.PublishFloat32Array("slam_cmd", []float32{1230})
	l.mu.Lock()
	l.mode = "manual"
	l.mu.Unlock()
	l.announce("Q114.mp3") // "Fernsteuerung eingeschaltet."
	return nil
}

// ManualDrive drives the robot in either SLAM mode (ctrl_vel Twist) or Direct mode (MCU 0x42).
func (l *LCMManager) ManualDrive(linMps, angRadS float64) error {
	l.mu.RLock()
	running := l.robRunning
	mode := l.mode
	l.mu.RUnlock()

	if running {
		if mode == "cleaning" || mode == "mapping" || mode == "docking" {
			_ = l.PauseCleaning()
		}
		return l.PublishTwist(linMps, angRadS)
	}
	// Direct mode: differential kinematics (wheel_base = 0.26m -> half = 0.13m), cm/s
	lCms := int(math.Round((linMps - angRadS*0.13) * 100.0))
	rCms := int(math.Round((linMps + angRadS*0.13) * 100.0))
	clamp := func(v int) int8 {
		if v > 50 {
			return 50
		}
		if v < -50 {
			return -50
		}
		return int8(v)
	}
	_, err := l.mcu.SendCommand(0x42, []byte{byte(clamp(lCms)), byte(clamp(rCms)), 0})
	return err
}

// SetBrushes toggles main & side brushes in either SLAM mode (peri_ctrl 0..10) or Direct mode (MCU 0x44/0x45 0..100).
func (l *LCMManager) SetBrushes(mainOn, sideOn bool) error {
	l.mu.RLock()
	running := l.robRunning
	l.mu.RUnlock()

	if running {
		var mVal, sVal int8
		if mainOn {
			mVal = 8
		}
		if sideOn {
			sVal = 8
		}
		return l.PublishPeripheral(-1, mVal, sVal)
	}
	var mVal, sVal int8
	if mainOn {
		mVal = 80
	}
	if sideOn {
		sVal = 80
	}
	_, err1 := l.mcu.SendCommand(0x44, []byte{byte(sVal), 0})
	_, err2 := l.mcu.SendCommand(0x45, []byte{byte(mVal), 0})
	if err1 != nil {
		return err1
	}
	return err2
}

func fanLevelToSpeed(level string) int8 {
	switch level {
	case "quiet":
		return 40
	case "standard":
		return 70
	case "turbo":
		return 100
	default:
		return 0
	}
}

// fanLevelToPeriSpeed maps UI suction levels to robControl's 0..10 Peripheral scale.
func fanLevelToPeriSpeed(level string) int8 {
	switch level {
	case "quiet":
		return 4
	case "standard":
		return 7
	case "turbo":
		return 10
	default:
		return 0
	}
}

// StartZoneClean publishes a clean rectangle to designate_area and starts area clean (clean_mode = 21).
func (l *LCMManager) StartZoneClean(x1, y1, x2, y2 float64) error {
	if err := l.ensureStackReady(); err != nil {
		return err
	}
	minX, maxX := math.Min(x1, x2), math.Max(x1, x2)
	minY, maxY := math.Min(y1, y2), math.Max(y1, y2)
	_ = l.PublishFloat32Array("slam_cmd", []float32{1801})
	time.Sleep(200 * time.Millisecond)
	_ = l.PublishFloat32Array("designate_area", []float32{float32(minX), float32(minY), float32(maxX), float32(maxY)})
	time.Sleep(150 * time.Millisecond)
	if err := l.PublishInt8("clean_mode", CleanModeAreaStart); err != nil {
		return err
	}
	l.mu.Lock()
	l.mode = "cleaning"
	l.lastActiveMode = "cleaning"
	vacSpd := fanLevelToPeriSpeed(l.fanLevel)
	l.mu.Unlock()
	if vacSpd == 0 {
		vacSpd = 7
	}
	_ = l.PublishPeripheral(vacSpd, 8, 8)
	l.announce("Q044.mp3") // "Okay, ich werde diesen Bereich reinigen."
	return nil
}

func (l *LCMManager) StartSLAM() error {
	if l.onWake != nil {
		l.onWake()
	}
	l.mu.Lock()
	if l.robRunning && l.slamRunning && l.navRunning {
		l.mu.Unlock()
		return nil
	}
	l.mu.Unlock()

	// Clean any stray stock processes first (note: ld-linux-aarch64.so.1 is their comm name)
	_ = exec.Command("killall", "nav_node", "slam_1_0", "robControl", "ld-linux-aarch64.so.1").Run()

	// Ensure /app is mounted and persistent map/log dirs exist on /userdata
	_ = os.MkdirAll("/userdata/app", 0755)
	_ = os.MkdirAll("/userdata/map", 0755)
	_ = os.MkdirAll("/userdata/slam", 0755)
	_ = os.MkdirAll("/userdata/robotbase/info", 0755)
	_ = os.MkdirAll("/userdata/data/cfg", 0755)
	// Redirect robControl's high-volume control.txt log off SLC NAND into tmpfs RAM
	_ = os.MkdirAll("/tmp/control/info", 0755)
	if fi, err := os.Lstat("/userdata/control"); err == nil && fi.Mode()&os.ModeSymlink == 0 {
		_ = os.RemoveAll("/userdata/control")
	}
	if _, err := os.Lstat("/userdata/control"); err != nil {
		_ = os.Symlink("/tmp/control", "/userdata/control")
	}
	_ = os.MkdirAll("/tmp/slam", 0755)
	_ = os.MkdirAll("/tmp/sd/logs", 0755)
	_ = os.MkdirAll("/tmp/logs", 0755)
	_ = os.MkdirAll("/tmp/map", 0755)
	_ = exec.Command("mount", "-o", "ro", "/dev/rknand0p7", "/userdata/app").Run()
	if _, err := os.Stat("/app"); err != nil {
		_ = os.Symlink("/userdata/app", "/app")
	}
	ensureLoopbackMulticast()

	ld := "/userdata/compat/lib/ld-linux-aarch64.so.1"
	if _, err := os.Stat(ld); err != nil {
		return fmt.Errorf("glibc compat missing at %s", ld)
	}

	// Release direct serial ownership cleanly
	l.lidar.StopLive()
	l.mcu.Pause()
	time.Sleep(250 * time.Millisecond)

	env := append(os.Environ(), "LCM_DEFAULT_URL=udpm://"+lcmGroupAddr)

	startProc := func(bin, logPath string) (*exec.Cmd, error) {
		cmd := exec.Command(ld, "--library-path", "/userdata/compat/lib:/app/lib", bin)
		cmd.Dir = "/app"
		cmd.Env = env
		var logFile *os.File
		if f, err := os.Create(logPath); err == nil {
			logFile = f
			cmd.Stdout = f
			cmd.Stderr = f
		}
		err := cmd.Start()
		if logFile != nil {
			_ = logFile.Close() // child inherited the fd; close parent copy to avoid leaks
		}
		if err != nil {
			return nil, err
		}
		return cmd, nil
	}

	rob, err := startProc("/app/robControl", "/tmp/robControl.log")
	if err != nil {
		l.mcu.Resume()
		return err
	}

	slam, err := startProc("/app/slam_1_0", "/tmp/slam.log")
	if err != nil {
		_ = rob.Process.Kill()
		l.mcu.Resume()
		return err
	}

	nav, err := startProc("/app/nav_node", "/tmp/nav.log")
	if err != nil {
		log.Printf("nav_node start failed (continuing with robControl+slam_1_0): %v", err)
	}

	l.mu.Lock()
	l.robCmd = rob
	l.slamCmd = slam
	l.navCmd = nav
	l.robRunning = true
	l.slamRunning = true
	l.navRunning = nav != nil
	l.channels = make(map[string]*LCMChannelStat)
	l.totalMsgs = 0
	l.mu.Unlock()

	go func(c *exec.Cmd) {
		_ = c.Wait()
		l.mu.Lock()
		if l.robCmd == c {
			l.robRunning = false
			l.robCmd = nil
		}
		l.mu.Unlock()
	}(rob)

	go func(c *exec.Cmd) {
		_ = c.Wait()
		l.mu.Lock()
		if l.slamCmd == c {
			l.slamRunning = false
			l.slamCmd = nil
		}
		l.mu.Unlock()
	}(slam)

	if nav != nil {
		go func(c *exec.Cmd) {
			_ = c.Wait()
			l.mu.Lock()
			if l.navCmd == c {
				l.navRunning = false
				l.navCmd = nil
			}
			l.mu.Unlock()
		}(nav)
	}

	return nil
}

func (l *LCMManager) ensureStackReady() error {
	l.mu.RLock()
	ready := l.robRunning && l.slamRunning && l.navRunning
	l.mu.RUnlock()
	if !ready {
		if err := l.StartSLAM(); err != nil {
			return err
		}
		time.Sleep(2200 * time.Millisecond)
	}
	return nil
}

// StartMapping launches the full local SLAM+Nav stack, enables Lidar SLAM (1801)
// and triggers global clean with map rebuild (clean_mode = 14).
func (l *LCMManager) StartMapping() error {
	if err := l.ensureStackReady(); err != nil {
		return err
	}
	_ = l.PublishFloat32Array("slam_cmd", []float32{1801})
	time.Sleep(250 * time.Millisecond)
	if err := l.PublishInt8("clean_mode", CleanModeGlobalMapRebuild); err != nil {
		return err
	}
	l.mu.Lock()
	l.mode = "mapping"
	l.lastActiveMode = "mapping"
	l.trail = nil
	l.mu.Unlock()
	l.announce("Q006.mp3") // "Initialisieren."
	return nil
}

// StartCleaning launches the full local SLAM+Nav stack, ensures Lidar SLAM is active,
// turns on vacuum blower & brushes via peri_ctrl, and triggers global clean (clean_mode = 11).
func (l *LCMManager) StartCleaning() error {
	if err := l.ensureStackReady(); err != nil {
		return err
	}
	_ = l.PublishFloat32Array("slam_cmd", []float32{1801})
	time.Sleep(250 * time.Millisecond)
	if err := l.PublishInt8("clean_mode", CleanModeGlobalStart); err != nil {
		return err
	}
	l.mu.Lock()
	l.mode = "cleaning"
	l.lastActiveMode = "cleaning"
	l.trail = nil
	vacSpd := fanLevelToPeriSpeed(l.fanLevel)
	l.mu.Unlock()
	if vacSpd == 0 {
		vacSpd = 7
	}
	_ = l.PublishPeripheral(vacSpd, 8, 8)
	l.announce("Q008.mp3") // "Reinigen macht mich glücklich."
	// Re-send once after 2.5s in case robControl was still exiting MCU dormant mode on cold start
	go func(v int8) {
		time.Sleep(2500 * time.Millisecond)
		l.mu.RLock()
		stillCleaning := l.mode == "cleaning" && l.robRunning
		l.mu.RUnlock()
		if stillCleaning {
			_ = l.PublishPeripheral(v, 8, 8)
		}
	}(vacSpd)
	return nil
}

// PauseCleaning pauses any active global clean or back-charge task and turns off vacuum/brushes.
func (l *LCMManager) PauseCleaning() error {
	l.mu.RLock()
	running := l.navRunning || l.slamRunning || l.robRunning
	l.mu.RUnlock()
	if running {
		_ = l.PublishPeripheral(0, 0, 0)
		_ = l.PublishInt8("clean_mode", CleanModeGlobalPause)
		_ = l.PublishInt8("clean_mode", CleanModeBackChargePause)
		_ = l.PublishTwist(0, 0)
		l.mu.Lock()
		l.mode = "paused"
		l.mu.Unlock()
		l.announce("Q007.mp3") // "Machen Sie eine Pause."
	}
	return nil
}

// ResumeCleaning continues a paused mapping or global clean (clean_mode = 13), keeping the previous mode label.
func (l *LCMManager) ResumeCleaning() error {
	l.mu.RLock()
	running := l.navRunning && l.slamRunning && l.robRunning
	vacSpd := fanLevelToPeriSpeed(l.fanLevel)
	prevMode := l.lastActiveMode
	l.mu.RUnlock()
	if prevMode != "mapping" {
		prevMode = "cleaning"
	}
	if !running {
		if prevMode == "mapping" {
			return l.StartMapping()
		}
		return l.StartCleaning()
	}
	if err := l.PublishInt8("clean_mode", CleanModeGlobalContinue); err != nil {
		return err
	}
	if prevMode == "cleaning" {
		if vacSpd == 0 {
			vacSpd = 7
		}
		_ = l.PublishPeripheral(vacSpd, 8, 8)
	}
	l.mu.Lock()
	l.mode = prevMode
	l.mu.Unlock()
	if prevMode == "mapping" {
		l.announce("Q006.mp3")
	} else {
		l.announce("Q008.mp3")
	}
	return nil
}

// SetFanLevel updates the desired suction level ("quiet", "standard", "turbo", "off").
// In Direct Mode it sends MCU 0x43 (0..100); in SLAM mode it publishes peri_ctrl (0..10) to robControl.
func (l *LCMManager) SetFanLevel(level string) error {
	spd := fanLevelToSpeed(level)
	periSpd := fanLevelToPeriSpeed(level)
	if spd == 0 {
		level = "off"
	}
	l.mu.Lock()
	l.fanLevel = level
	running := l.robRunning
	l.mu.Unlock()

	switch level {
	case "quiet":
		l.announce("Q161.mp3") // "Leises Level."
	case "standard":
		l.announce("Q162.mp3") // "Standard-Level."
	case "turbo":
		l.announce("Q163.mp3") // "Power-Level."
	}

	if !running {
		_, err := l.mcu.SendCommand(0x43, []byte{byte(spd), 0})
		return err
	}
	return l.PublishPeripheralVacuum(periSpd)
}

// ReturnToDock instructs nav_node to navigate back to the charging dock (clean_mode = 41).
func (l *LCMManager) ReturnToDock() error {
	if err := l.ensureStackReady(); err != nil {
		return err
	}
	if err := l.PublishInt8("clean_mode", CleanModeBackChargeStart); err != nil {
		return err
	}
	_ = l.PublishPeripheral(0, 0, 0)
	l.mu.Lock()
	l.mode = "docking"
	l.mu.Unlock()
	l.announce("Q010.mp3") // "Reinigungsaufgabe abgeschlossen. Ich fahre zur Ladestation."
	return nil
}

func (l *LCMManager) StopSLAM() {
	l.mu.RLock()
	wasRunning := l.navRunning || l.slamRunning || l.robRunning
	hasMap := l.mapValid
	l.mu.RUnlock()
	if hasMap {
		_ = l.SaveMapNow()
	}
	if wasRunning {
		_ = l.PublishPeripheral(0, 0, 0)
		_ = l.PublishInt8("clean_mode", CleanModeGlobalPause)
		_ = l.PublishFloat32Array("slam_cmd", []float32{1802})
		time.Sleep(350 * time.Millisecond)
	}

	l.mu.Lock()
	rob := l.robCmd
	slam := l.slamCmd
	nav := l.navCmd
	l.robCmd = nil
	l.slamCmd = nil
	l.navCmd = nil
	l.robRunning = false
	l.slamRunning = false
	l.navRunning = false
	l.mode = "idle"
	l.mu.Unlock()

	if nav != nil && nav.Process != nil {
		_ = nav.Process.Kill()
	}
	if slam != nil && slam.Process != nil {
		_ = slam.Process.Kill()
	}
	if rob != nil && rob.Process != nil {
		_ = rob.Process.Kill()
	}
	setGPIO14(false)
	time.Sleep(250 * time.Millisecond)
	l.mcu.Resume()
}

func (l *LCMManager) Status() LCMStatus {
	l.mu.RLock()
	defer l.mu.RUnlock()
	chans := make([]LCMChannelStat, 0, len(l.channels))
	for _, c := range l.channels {
		chans = append(chans, *c)
	}
	sort.Slice(chans, func(i, j int) bool { return chans[i].Name < chans[j].Name })
	return LCMStatus{
		Listening:   l.listening,
		SLAMRunning: l.slamRunning,
		RobRunning:  l.robRunning,
		NavRunning:  l.navRunning,
		Mode:           l.mode,
		FanLevel:       l.fanLevel,
		SlamBatteryPct: l.slamBatteryPct,
		TotalMsgs:   l.totalMsgs,
		Channels:    chans,
		HasMap:      l.mapValid,
		MapWidth:    l.mapW,
		MapHeight:   l.mapH,
		MapRes:      l.mapRes,
		PoseX:       l.poseX,
		PoseY:       l.poseY,
		PoseYaw:     l.poseYaw,
		HasPose:     l.hasPose,
		HasDock:     l.hasDock,
		DockX:       l.dockX,
		DockY:       l.dockY,
		TrailCount:  len(l.trail),
		LastError:   l.lastErr,
		LastPubInfo: l.lastPub,
	}
}
