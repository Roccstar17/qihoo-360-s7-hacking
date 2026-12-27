package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

type MQTTConfig struct {
	Enabled  bool   `json:"enabled"`
	Broker   string `json:"broker"` // host:port, e.g. 192.168.178.10:1883
	Username string `json:"username"`
	Password string `json:"password"`
	Prefix   string `json:"prefix"` // e.g. qihoo360s7
}

type MQTTStatus struct {
	Enabled   bool   `json:"enabled"`
	Connected bool   `json:"connected"`
	Broker    string `json:"broker"`
	LastError string `json:"last_error"`
}

type MQTTBridge struct {
	cfgPath string
	mcu     *MCUManager
	lidar   *LidarManager
	audio   *AudioManager
	lcm     *LCMManager

	mu        sync.RWMutex
	cfg       MQTTConfig
	connected bool
	lastErr   string
	reloadCh  chan struct{}
}

func NewMQTTBridge(cfgPath string, mcu *MCUManager, lidar *LidarManager, audio *AudioManager, lcm *LCMManager) *MQTTBridge {
	b := &MQTTBridge{
		cfgPath:  cfgPath,
		mcu:      mcu,
		lidar:    lidar,
		audio:    audio,
		lcm:      lcm,
		reloadCh: make(chan struct{}, 1),
		cfg: MQTTConfig{
			Enabled: false,
			Broker:  "192.168.178.10:1883",
			Prefix:  "qihoo360s7",
		},
	}
	b.loadConfig()
	return b
}

func (b *MQTTBridge) loadConfig() {
	raw, err := os.ReadFile(b.cfgPath)
	if err != nil {
		return
	}
	var c MQTTConfig
	if err := json.Unmarshal(raw, &c); err == nil {
		if c.Prefix == "" {
			c.Prefix = "qihoo360s7"
		}
		b.mu.Lock()
		b.cfg = c
		b.mu.Unlock()
	}
}

func (b *MQTTBridge) SaveConfig(c MQTTConfig) error {
	c.Broker = strings.TrimSpace(c.Broker)
	c.Prefix = strings.Trim(strings.TrimSpace(c.Prefix), "/")
	if c.Prefix == "" {
		c.Prefix = "qihoo360s7"
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(b.cfgPath, raw, 0600); err != nil {
		return err
	}
	b.mu.Lock()
	b.cfg = c
	b.mu.Unlock()
	select {
	case b.reloadCh <- struct{}{}:
	default:
	}
	return nil
}

func (b *MQTTBridge) Config() MQTTConfig {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.cfg
}

func (b *MQTTBridge) Status() MQTTStatus {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return MQTTStatus{
		Enabled:   b.cfg.Enabled,
		Connected: b.connected,
		Broker:    b.cfg.Broker,
		LastError: b.lastErr,
	}
}

func (b *MQTTBridge) setStatus(conn bool, errStr string) {
	b.mu.Lock()
	b.connected = conn
	b.lastErr = errStr
	b.mu.Unlock()
}

func (b *MQTTBridge) Start() {
	go b.loop()
}

func (b *MQTTBridge) loop() {
	for {
		cfg := b.Config()
		if !cfg.Enabled || cfg.Broker == "" {
			b.setStatus(false, "")
			<-b.reloadCh
			continue
		}
		err := b.runSession(cfg)
		if err != nil {
			b.setStatus(false, err.Error())
			log.Printf("MQTT session ended: %v", err)
		}
		select {
		case <-b.reloadCh:
		case <-time.After(5 * time.Second):
		}
	}
}

// --- Minimal pure-Go MQTT 3.1.1 wire helpers ---

func encodeMQTTString(s string) []byte {
	n := len(s)
	out := make([]byte, 2+n)
	out[0] = byte(n >> 8)
	out[1] = byte(n & 0xff)
	copy(out[2:], s)
	return out
}

func encodeRemLen(n int) []byte {
	var out []byte
	for {
		d := byte(n % 128)
		n /= 128
		if n > 0 {
			d |= 0x80
		}
		out = append(out, d)
		if n == 0 {
			break
		}
	}
	return out
}

func mqttConnectPacket(clientID, user, pass, willTopic, willMsg string) []byte {
	var vh []byte
	vh = append(vh, encodeMQTTString("MQTT")...)
	vh = append(vh, 0x04) // MQTT 3.1.1
	flags := byte(0x02)   // CleanSession
	if willTopic != "" {
		flags |= 0x04 | 0x20 // WillFlag + WillRetain
	}
	if user != "" {
		flags |= 0x80
		if pass != "" {
			flags |= 0x40
		}
	}
	vh = append(vh, flags)
	vh = append(vh, 0x00, 30) // KeepAlive = 30s

	var pl []byte
	pl = append(pl, encodeMQTTString(clientID)...)
	if willTopic != "" {
		pl = append(pl, encodeMQTTString(willTopic)...)
		pl = append(pl, encodeMQTTString(willMsg)...)
	}
	if user != "" {
		pl = append(pl, encodeMQTTString(user)...)
		if pass != "" {
			pl = append(pl, encodeMQTTString(pass)...)
		}
	}
	body := append(vh, pl...)
	pkt := []byte{0x10}
	pkt = append(pkt, encodeRemLen(len(body))...)
	pkt = append(pkt, body...)
	return pkt
}

func mqttPublishPacket(topic string, payload []byte, retain bool) []byte {
	hdr := byte(0x30)
	if retain {
		hdr |= 0x01
	}
	body := append(encodeMQTTString(topic), payload...)
	pkt := []byte{hdr}
	pkt = append(pkt, encodeRemLen(len(body))...)
	pkt = append(pkt, body...)
	return pkt
}

func mqttSubscribePacket(pktID uint16, topic string) []byte {
	body := []byte{byte(pktID >> 8), byte(pktID & 0xff)}
	body = append(body, encodeMQTTString(topic)...)
	body = append(body, 0x00) // QoS 0
	pkt := []byte{0x82}
	pkt = append(pkt, encodeRemLen(len(body))...)
	pkt = append(pkt, body...)
	return pkt
}

func readMQTTPacket(r *bufio.Reader) (byte, []byte, error) {
	hdr, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	mult := 1
	rem := 0
	for i := 0; i < 4; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, nil, err
		}
		rem += int(b&0x7f) * mult
		if (b & 0x80) == 0 {
			break
		}
		mult *= 128
	}
	payload := make([]byte, rem)
	if rem > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return hdr, payload, nil
}

func (b *MQTTBridge) runSession(cfg MQTTConfig) error {
	addr := cfg.Broker
	if !strings.Contains(addr, ":") {
		addr += ":1883"
	}
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()

	var wmu sync.Mutex
	writePkt := func(p []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := conn.Write(p)
		return err
	}
	pub := func(topic string, data any, retain bool) error {
		var raw []byte
		switch v := data.(type) {
		case string:
			raw = []byte(v)
		case []byte:
			raw = v
		default:
			raw, _ = json.Marshal(v)
		}
		return writePkt(mqttPublishPacket(topic, raw, retain))
	}

	availTopic := cfg.Prefix + "/status"
	if err := writePkt(mqttConnectPacket("qihoo-360-s7", cfg.Username, cfg.Password, availTopic, "offline")); err != nil {
		return err
	}

	rd := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	hdr, resp, err := readMQTTPacket(rd)
	if err != nil {
		return err
	}
	if (hdr>>4) != 2 || len(resp) < 2 || resp[1] != 0 {
		return fmt.Errorf("MQTT CONNACK rejected (hdr=0x%x resp=%x)", hdr, resp)
	}
	_ = conn.SetReadDeadline(time.Time{})

	b.setStatus(true, "")
	log.Printf("MQTT connected to %s (prefix=%s)", addr, cfg.Prefix)

	// Subscribe to command wildcard
	_ = writePkt(mqttSubscribePacket(1, cfg.Prefix+"/cmd/#"))
	// Publish online + Home Assistant Auto-Discovery configs
	_ = pub(availTopic, "online", true)
	b.publishHADiscovery(cfg.Prefix, pub)

	// Reader goroutine for incoming HA commands
	errCh := make(chan error, 1)
	go func() {
		for {
			h, pl, err := readMQTTPacket(rd)
			if err != nil {
				errCh <- err
				return
			}
			if (h >> 4) == 3 && len(pl) >= 2 { // PUBLISH
				tlen := int(pl[0])<<8 | int(pl[1])
				if 2+tlen <= len(pl) {
					topic := string(pl[2 : 2+tlen])
					qos := (h >> 1) & 0x03
					pStart := 2 + tlen
					if qos > 0 {
						pStart += 2
					}
					if pStart <= len(pl) {
						b.handleCommand(cfg.Prefix, topic, string(pl[pStart:]))
					}
				}
			}
		}
	}()

	pubTicker := time.NewTicker(3 * time.Second)
	pingTicker := time.NewTicker(15 * time.Second)
	defer pubTicker.Stop()
	defer pingTicker.Stop()

	for {
		select {
		case <-b.reloadCh:
			_ = pub(availTopic, "offline", true)
			return nil
		case err := <-errCh:
			return err
		case <-pingTicker.C:
			if err := writePkt([]byte{0xc0, 0x00}); err != nil {
				return err
			}
		case <-pubTicker.C:
			sys := readSysStats()
			m := b.mcu.Latest()
			l := b.lidar.Snapshot()
			lcmSt := b.lcm.Status()
			vacState := "idle"
			switch lcmSt.Mode {
			case "cleaning", "mapping":
				vacState = "cleaning"
			case "docking":
				vacState = "returning"
			case "paused":
				vacState = "paused"
			default:
				if m != nil && !lcmSt.RobRunning && (m.Flags.B35&0x10) != 0 {
					vacState = "docked"
				}
			}
			state := map[string]any{
				"state":           vacState,
				"fan_speed":       lcmSt.FanLevel,
				"uptime":          int(sys.UptimeSec),
				"wifi_dbm":        sys.WifiDBM,
				"mem_free_mb":     sys.MemFreeKB / 1024,
				"lidar_rpm":       l.RPM,
				"lidar_running":   l.Running,
				"battery_voltage": 0.0,
				"bumper_l":        false,
				"bumper_r":        false,
				"lidar_bumper":    false,
				"dustbin_removed": false,
			}
			if m != nil {
				state["battery_voltage"] = m.Voltage
				state["bumper_l"] = m.Flags.BumperL
				state["bumper_r"] = m.Flags.BumperR
				state["lidar_bumper"] = m.Flags.LidarBumper
				state["dustbin_removed"] = m.Flags.DustbinRemoved
			}
			if err := pub(cfg.Prefix+"/state", state, false); err != nil {
				return err
			}
		}
	}
}

func (b *MQTTBridge) publishHADiscovery(prefix string, pub func(string, any, bool) error) {
	dev := map[string]any{
		"identifiers":  []string{"qihoo_360_s7"},
		"name":         "Qihoo 360 S7",
		"manufacturer": "Qihoo 360",
		"model":        "S7 (RK3308 Local)",
	}
	avail := prefix + "/status"
	st := prefix + "/state"

	// Vacuum entity
	_ = pub("homeassistant/vacuum/qihoo_360_s7/config", map[string]any{
		"name":                    "360 S7 Staubsauger",
		"unique_id":               "qihoo_360_s7_vacuum",
		"schema":                  "state",
		"state_topic":             st,
		"availability_topic":      avail,
		"command_topic":           prefix + "/cmd/vacuum",
		"set_fan_speed_topic":     prefix + "/cmd/fan_speed",
		"fan_speed_list":          []string{"off", "quiet", "standard", "turbo"},
		"supported_features":      []string{"start", "pause", "stop", "return_home", "locate", "fan_speed"},
		"device":                  dev,
	}, true)

	// Sensors
	sensors := []struct {
		id, name, tmpl, unit, dclass string
	}{
		{"voltage", "Spannung", "{{ value_json.battery_voltage }}", "V", "voltage"},
		{"wifi_rssi", "WLAN Signal", "{{ value_json.wifi_dbm }}", "dBm", "signal_strength"},
		{"lidar_rpm", "Lidar RPM", "{{ value_json.lidar_rpm }}", "RPM", ""},
		{"uptime", "Uptime", "{{ value_json.uptime }}", "s", "duration"},
	}
	for _, s := range sensors {
		cfg := map[string]any{
			"name":               s.name,
			"unique_id":          "qihoo_360_s7_" + s.id,
			"state_topic":        st,
			"availability_topic": avail,
			"value_template":     s.tmpl,
			"unit_of_measurement": s.unit,
			"device":             dev,
		}
		if s.dclass != "" {
			cfg["device_class"] = s.dclass
		}
		_ = pub("homeassistant/sensor/qihoo_360_s7_"+s.id+"/config", cfg, true)
	}

	// Binary sensors
	bins := []struct {
		id, name, tmpl, dclass string
	}{
		{"bumper_l", "Bumper Links", "{{ 'ON' if value_json.bumper_l else 'OFF' }}", "problem"},
		{"bumper_r", "Bumper Rechts", "{{ 'ON' if value_json.bumper_r else 'OFF' }}", "problem"},
		{"lidar_bumper", "Angehoben (Rad-Schalter)", "{{ 'ON' if value_json.lidar_bumper else 'OFF' }}", "problem"},
		{"dustbin", "Staubbehälter fehlt", "{{ 'ON' if value_json.dustbin_removed else 'OFF' }}", "problem"},
	}
	for _, bs := range bins {
		_ = pub("homeassistant/binary_sensor/qihoo_360_s7_"+bs.id+"/config", map[string]any{
			"name":               bs.name,
			"unique_id":          "qihoo_360_s7_" + bs.id,
			"state_topic":        st,
			"availability_topic": avail,
			"value_template":     bs.tmpl,
			"device_class":       bs.dclass,
			"device":             dev,
		}, true)
	}

	// Action buttons
	buttons := []struct {
		id, name, topic, payload string
	}{
		{"lidar_scan", "Lidar Einzel-Scan", prefix + "/cmd/lidar", "scan"},
		{"locate", "Sprachansage (Finden)", prefix + "/cmd/vacuum", "locate"},
		{"estop", "Not-Aus", prefix + "/cmd/vacuum", "stop"},
	}
	for _, bt := range buttons {
		_ = pub("homeassistant/button/qihoo_360_s7_"+bt.id+"/config", map[string]any{
			"name":               bt.name,
			"unique_id":          "qihoo_360_s7_" + bt.id,
			"command_topic":      bt.topic,
			"payload_press":      bt.payload,
			"availability_topic": avail,
			"device":             dev,
		}, true)
	}
}

func (b *MQTTBridge) handleCommand(prefix, topic, payload string) {
	sub := strings.TrimPrefix(topic, prefix+"/cmd/")
	p := strings.TrimSpace(strings.ToLower(payload))
	log.Printf("MQTT cmd %s = %q", sub, p)

	switch sub {
	case "vacuum":
		switch p {
		case "start":
			go func() { _ = b.lcm.StartCleaning() }()
		case "map", "mapping":
			go func() { _ = b.lcm.StartMapping() }()
		case "locate":
			_ = b.audio.Play("Q045.mp3", 75)
		case "pause":
			_ = b.lcm.PauseCleaning()
			b.mcu.StopAllActuators()
		case "stop":
			b.lcm.StopSLAM()
			b.mcu.StopAllActuators()
			b.lidar.StopLive()
		case "return_home":
			go func() { _ = b.lcm.ReturnToDock() }()
		}
	case "fan_speed":
		_ = b.lcm.SetFanLevel(p)
	case "lidar":
		if p == "scan" {
			go b.lidar.SingleScan()
		} else if p == "start" {
			b.lidar.StartLive()
		} else if p == "stop" {
			b.lidar.StopLive()
		}
	case "audio":
		if p == "stop" {
			b.audio.Stop()
		} else {
			_ = b.audio.Play(strings.TrimSpace(payload), 75)
		}
	case "led":
		var t, b1, b2 int
		if _, err := fmt.Sscanf(p, "%d,%d,%d", &t, &b1, &b2); err == nil {
			_, _ = b.mcu.SendCommand(0x46, []byte{byte(t), byte(b1), byte(b2), 0})
		}
	}
}
