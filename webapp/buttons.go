package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	evKey           = 1
	longPressWindow = 2500 * time.Millisecond
)

type ButtonStatus struct {
	PowerPressed bool   `json:"power_pressed"`
	HomePressed  bool   `json:"home_pressed"`
	LastEvent    string `json:"last_event"`
	Seq          uint64 `json:"seq"`
}

type ButtonManager struct {
	lcm   *LCMManager
	mcu   *MCUManager
	lidar *LidarManager
	audio *AudioManager

	mu           sync.RWMutex
	powerPressed bool
	homePressed  bool
	lastEvent    string
	seq          uint64
}

func NewButtonManager(lcm *LCMManager, mcu *MCUManager, lidar *LidarManager, audio *AudioManager) *ButtonManager {
	return &ButtonManager{
		lcm:   lcm,
		mcu:   mcu,
		lidar: lidar,
		audio: audio,
	}
}

func (b *ButtonManager) Status() ButtonStatus {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return ButtonStatus{
		PowerPressed: b.powerPressed,
		HomePressed:  b.homePressed,
		LastEvent:    b.lastEvent,
		Seq:          b.seq,
	}
}

func (b *ButtonManager) LastEvent() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.lastEvent
}

func (b *ButtonManager) setEvent(s string) {
	b.mu.Lock()
	b.seq++
	b.lastEvent = fmt.Sprintf("%s (%s)", s, time.Now().Format("15:04:05"))
	b.mu.Unlock()
	log.Printf("Button: %s", s)
}

func findInputDeviceByName(target string) string {
	matches, _ := filepath.Glob("/sys/class/input/event*/device/name")
	for _, m := range matches {
		raw, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(raw)) == target {
			evName := filepath.Base(filepath.Dir(filepath.Dir(m)))
			return "/dev/input/" + evName
		}
	}
	return ""
}

func setGPIOOutput(pin int, high bool) {
	pinStr := fmt.Sprintf("%d", pin)
	_ = os.WriteFile("/sys/class/gpio/export", []byte(pinStr), 0644)
	_ = os.WriteFile("/sys/class/gpio/gpio"+pinStr+"/direction", []byte("out"), 0644)
	val := "0"
	if high {
		val = "1"
	}
	_ = os.WriteFile("/sys/class/gpio/gpio"+pinStr+"/value", []byte(val), 0644)
}

// PowerOffRobot cleanly stops SLAM/motors/Lidar, syncs NAND, and drops the hardware power latch (gpio20 & gpio66).
func (b *ButtonManager) PowerOffRobot() {
	b.setEvent("Power-Off (Langdruck)")
	if b.audio != nil && b.audio.Status().VoiceEnabled {
		b.audio.Announce("Q022.mp3") // "Auf Wiedersehen!"
		time.Sleep(1300 * time.Millisecond)
	}
	b.audio.Stop()
	b.lidar.StopLive()
	b.lcm.StopSLAM()
	b.mcu.StopAllActuators()
	_, _ = b.mcu.SendCommand(0x46, []byte{1, 0, 3, 0}) // LEDs off
	time.Sleep(150 * time.Millisecond)
	syscall.Sync()

	// Exact sequence from robControl::setPowerOff(): gpio 20 = 0, gpio 66 = 0
	setGPIOOutput(20, false)
	setGPIOOutput(66, false)
	time.Sleep(200 * time.Millisecond)
	_ = exec.Command("poweroff", "-f").Run()
}

func (b *ButtonManager) Start() {
	pwrDev := findInputDeviceByName("key-pwr")
	if pwrDev == "" {
		pwrDev = "/dev/input/event2"
	}
	homeDev := findInputDeviceByName("key-home")
	if homeDev == "" {
		homeDev = "/dev/input/event3"
	}
	go b.watchPower(pwrDev)
	go b.watchHome(homeDev)
}

func (b *ButtonManager) watchPower(dev string) {
	f, err := os.Open(dev)
	if err != nil {
		log.Printf("key-pwr open %s: %v", dev, err)
		return
	}
	defer f.Close()
	log.Printf("Watching key-pwr on %s", dev)

	var buf [24]byte // 64-bit Linux input_event: int64 sec, int64 usec, uint16 type, uint16 code, int32 value
	var pressed bool
	var longFired bool
	var timer *time.Timer
	var tmu sync.Mutex

	for {
		n, err := f.Read(buf[:])
		if err != nil {
			time.Sleep(time.Second)
			continue
		}
		if n != 24 {
			continue
		}
		evType := binary.LittleEndian.Uint16(buf[16:18])
		val := int32(binary.LittleEndian.Uint32(buf[20:24]))
		if evType != evKey {
			continue
		}

		tmu.Lock()
		if val == 1 && !pressed {
			pressed = true
			longFired = false
			b.mu.Lock()
			b.powerPressed = true
			b.mu.Unlock()
			timer = time.AfterFunc(longPressWindow, func() {
				tmu.Lock()
				if pressed {
					longFired = true
					tmu.Unlock()
					b.PowerOffRobot()
					return
				}
				tmu.Unlock()
			})
		} else if val == 0 && pressed {
			pressed = false
			b.mu.Lock()
			b.powerPressed = false
			b.mu.Unlock()
			if timer != nil {
				timer.Stop()
				timer = nil
			}
			wasLong := longFired
			tmu.Unlock()

			if !wasLong {
				b.onPowerShortPress()
			}
			continue
		}
		tmu.Unlock()
	}
}

func (b *ButtonManager) onPowerShortPress() {
	st := b.lcm.Status()
	switch st.Mode {
	case "cleaning", "mapping", "docking":
		b.setEvent("Power kurz -> Pause")
		_ = b.lcm.PauseCleaning()
	case "paused":
		b.setEvent("Power kurz -> Fortfahren")
		go func() { _ = b.lcm.ResumeCleaning() }()
	default:
		b.setEvent("Power kurz -> Reinigung starten")
		go func() { _ = b.lcm.StartCleaning() }()
	}
}

func (b *ButtonManager) watchHome(dev string) {
	f, err := os.Open(dev)
	if err != nil {
		log.Printf("key-home open %s: %v", dev, err)
		return
	}
	defer f.Close()
	log.Printf("Watching key-home on %s", dev)

	var buf [24]byte
	var pressed bool
	for {
		n, err := f.Read(buf[:])
		if err != nil {
			time.Sleep(time.Second)
			continue
		}
		if n != 24 {
			continue
		}
		evType := binary.LittleEndian.Uint16(buf[16:18])
		val := int32(binary.LittleEndian.Uint32(buf[20:24]))
		if evType != evKey {
			continue
		}
		if val == 1 {
			pressed = true
			b.mu.Lock()
			b.homePressed = true
			b.mu.Unlock()
		} else if val == 0 && pressed {
			pressed = false
			b.mu.Lock()
			b.homePressed = false
			b.mu.Unlock()
			st := b.lcm.Status()
			if st.Mode == "docking" {
				b.setEvent("Home kurz -> Rückfahrt pausiert")
				_ = b.lcm.PauseCleaning()
			} else {
				b.setEvent("Home kurz -> Ladestation")
				go func() { _ = b.lcm.ReturnToDock() }()
			}
		}
	}
}
