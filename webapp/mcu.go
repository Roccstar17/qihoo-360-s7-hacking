package main

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"sync"
	"time"
)

type IMUData struct {
	AX int16 `json:"ax"`
	AY int16 `json:"ay"`
	AZ int16 `json:"az"`
	GX int16 `json:"gx"`
	GY int16 `json:"gy"`
	GZ int16 `json:"gz"`
}

type WheelSpeeds struct {
	L int16 `json:"l"`
	R int16 `json:"r"`
}

type MotorCurrents struct {
	WL uint8 `json:"wl"`
	WR uint8 `json:"wr"`
	SB uint8 `json:"sb"`
	MB uint8 `json:"mb"`
}

type MCUFlags struct {
	B35            uint8 `json:"b35"`
	B36            uint8 `json:"b36"`
	B37            uint8 `json:"b37"`
	BumperL        bool  `json:"bumper_l"`
	BumperR        bool  `json:"bumper_r"`
	LidarBumper    bool  `json:"lidar_bumper"`
	DustbinRemoved bool  `json:"dustbin_removed"`
}

type MCUTelemetry struct {
	Seq       uint8         `json:"seq"`
	Voltage   float64       `json:"voltage"`
	IMU       IMUData       `json:"imu"`
	Val16     uint16        `json:"val16"`
	WheelMMS  WheelSpeeds   `json:"wheel_mm_s"`
	Wall      int16         `json:"wall"`
	Currents  MotorCurrents `json:"currents"`
	Cliff     [4]uint8      `json:"cliff"`
	IR        [2]uint8      `json:"ir"`
	Flags     MCUFlags      `json:"flags"`
	Bytes     [38]uint8     `json:"bytes"`
	UpdatedAt int64         `json:"updated_at"`
}

type MCUInfo struct {
	DeviceHex   string `json:"device_hex"`
	DeviceASCII string `json:"device_ascii"`
	RTCHex      string `json:"rtc_hex"`
	LastReply   string `json:"last_reply"`
}

type MCUManager struct {
	devPath string
	mu      sync.RWMutex
	wmu     sync.Mutex
	f       *os.File
	paused  bool
	latest  *MCUTelemetry
	info    MCUInfo
}

func NewMCUManager(devPath string) *MCUManager {
	return &MCUManager{devPath: devPath}
}

func (m *MCUManager) Pause() {
	m.wmu.Lock()
	m.paused = true
	if m.f != nil {
		_ = m.f.Close()
		m.f = nil
	}
	m.wmu.Unlock()
}

func (m *MCUManager) Resume() {
	m.wmu.Lock()
	m.paused = false
	m.wmu.Unlock()
}

func (m *MCUManager) IsPaused() bool {
	m.wmu.Lock()
	defer m.wmu.Unlock()
	return m.paused
}

func (m *MCUManager) Start() {
	go m.readLoop()
}

func (m *MCUManager) openPort() error {
	m.wmu.Lock()
	defer m.wmu.Unlock()
	if m.paused {
		return fmt.Errorf("MCU paused (SLAM mode active)")
	}
	if m.f != nil {
		return nil
	}
	f, err := openSerial115200(m.devPath)
	if err != nil {
		return err
	}
	m.f = f
	return nil
}

func (m *MCUManager) readLoop() {
	buf := make([]byte, 256)
	var state int
	var ptype, plen byte
	var payload [64]byte
	var idx int

	for {
		if m.IsPaused() {
			time.Sleep(250 * time.Millisecond)
			continue
		}
		if err := m.openPort(); err != nil {
			time.Sleep(1 * time.Second)
			continue
		}
		m.wmu.Lock()
		f := m.f
		m.wmu.Unlock()

		n, err := f.Read(buf)
		if err != nil {
			log.Printf("MCU read error: %v", err)
			m.wmu.Lock()
			if m.f != nil {
				m.f.Close()
				m.f = nil
			}
			m.wmu.Unlock()
			time.Sleep(time.Second)
			continue
		}

		for i := 0; i < n; i++ {
			b := buf[i]
			switch state {
			case 0:
				if b == 0x5a {
					state = 1
				}
			case 1:
				if b == 0xa5 {
					state = 2
				} else if b != 0x5a {
					state = 0
				}
			case 2:
				ptype = b
				state = 3
			case 3:
				plen = b
				if plen == 0 || int(plen) > len(payload) {
					state = 0
				} else {
					idx = 0
					state = 4
				}
			case 4:
				if idx < int(plen) {
					payload[idx] = b
					idx++
				} else {
					// Verify checksum: (~XOR(ptype, plen, payload...)) & 0xFF
					x := ptype ^ plen
					for j := 0; j < int(plen); j++ {
						x ^= payload[j]
					}
					if (^x)&0xff == b {
						m.handlePacket(ptype, payload[:plen])
					}
					state = 0
				}
			}
		}
	}
}

func (m *MCUManager) handlePacket(ptype byte, p []byte) {
	if ptype == 0x41 && len(p) == 38 {
		var raw [38]uint8
		copy(raw[:], p)
		t := &MCUTelemetry{
			Seq:     p[1],
			Voltage: float64(p[37]) / 10.0,
			IMU: IMUData{
				AX: int16(binary.LittleEndian.Uint16(p[4:6])),
				AY: int16(binary.LittleEndian.Uint16(p[6:8])),
				AZ: int16(binary.LittleEndian.Uint16(p[8:10])),
				GX: int16(binary.LittleEndian.Uint16(p[10:12])),
				GY: int16(binary.LittleEndian.Uint16(p[12:14])),
				GZ: int16(binary.LittleEndian.Uint16(p[14:16])),
			},
			Val16: binary.LittleEndian.Uint16(p[16:18]),
			WheelMMS: WheelSpeeds{
				L: int16(binary.LittleEndian.Uint16(p[18:20])),
				R: int16(binary.LittleEndian.Uint16(p[20:22])),
			},
			Wall: int16(binary.LittleEndian.Uint16(p[22:24])),
			Currents: MotorCurrents{
				WL: p[24],
				WR: p[25],
				SB: p[26],
				MB: p[27],
			},
			Cliff: [4]uint8{p[28], p[29], p[30], p[31]},
			IR:    [2]uint8{p[33], p[34]},
			Flags: MCUFlags{
				B35:            p[35],
				B36:            p[36],
				B37:            p[37],
				BumperL:        (p[35] & 0x01) != 0,
				BumperR:        (p[35] & 0x02) != 0,
				LidarBumper:    (p[35] & 0x04) != 0,
				DustbinRemoved: (p[36] & 0x04) == 0,
			},
			Bytes:     raw,
			UpdatedAt: time.Now().UnixMilli(),
		}
		m.mu.Lock()
		wasLifted := m.latest != nil && m.latest.Flags.LidarBumper
		m.latest = t
		m.mu.Unlock()
		if !wasLifted && t.Flags.LidarBumper {
			// Direct-mode safety stop when lifted off the floor
			go m.StopAllActuators()
		}
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	hx := hex.EncodeToString(p)
	m.info.LastReply = fmt.Sprintf("0x%02x (%dB): %s", ptype, len(p), hx)
	if ptype == 0x40 {
		m.info.DeviceHex = hx
		ascii := make([]byte, 0, len(p))
		for _, c := range p {
			if c >= 32 && c < 127 {
				ascii = append(ascii, c)
			} else {
				ascii = append(ascii, '.')
			}
		}
		m.info.DeviceASCII = string(ascii)
	} else if ptype == 0x47 {
		m.info.RTCHex = hx
	}
}

// StopAllActuators immediately halts wheels, vacuum blower, and both brushes in Direct Mode.
func (m *MCUManager) StopAllActuators() {
	_, _ = m.SendCommand(0x42, []byte{0, 0, 0})
	_, _ = m.SendCommand(0x43, []byte{0, 0})
	_, _ = m.SendCommand(0x44, []byte{0, 0})
	_, _ = m.SendCommand(0x45, []byte{0, 0})
}

func (m *MCUManager) SendCommand(cmd byte, payload []byte) (byte, error) {
	if err := m.openPort(); err != nil {
		return 0, err
	}
	frame := make([]byte, 0, 5+len(payload))
	frame = append(frame, 0xff, 0xfe, cmd, byte(len(payload)))
	frame = append(frame, payload...)
	var cs byte
	for _, b := range frame {
		cs ^= b
	}
	frame = append(frame, cs)

	m.wmu.Lock()
	defer m.wmu.Unlock()
	if m.f == nil {
		return 0, fmt.Errorf("serial port not open")
	}
	_, err := m.f.Write(frame)
	return cs, err
}

func (m *MCUManager) Latest() *MCUTelemetry {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.latest == nil {
		return nil
	}
	cp := *m.latest
	return &cp
}

func (m *MCUManager) Info() MCUInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.info
}
