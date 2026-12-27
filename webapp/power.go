package main

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	idlePowerSaveDelay = 30 * time.Second
	idleLedOffDelay    = 2 * time.Minute
	manualIdleTimeout  = 60 * time.Second
	slamPausedTimeout  = 5 * time.Minute
	offDockAutoOff     = 15 * time.Minute
)

type PowerStatus struct {
	PowerSave    bool `json:"power_save"`
	CoresOnline  int  `json:"cores_online"`
	MaxFreqKHz   int  `json:"max_freq_khz"`
	IdleSec      int  `json:"idle_sec"`
	AutoOffInSec int  `json:"auto_off_in_sec"` // >0 only when off-dock on battery and idle
}

type PowerManager struct {
	lcm     *LCMManager
	mcu     *MCUManager
	lidar   *LidarManager
	buttons *ButtonManager

	mu           sync.RWMutex
	lastActivity time.Time
	powerSave    bool
	ledDimmed    bool
	pausedSince  time.Time
}

func NewPowerManager(lcm *LCMManager, mcu *MCUManager, lidar *LidarManager, buttons *ButtonManager) *PowerManager {
	return &PowerManager{
		lcm:          lcm,
		mcu:          mcu,
		lidar:        lidar,
		buttons:      buttons,
		lastActivity: time.Now(),
	}
}

func (p *PowerManager) Touch() {
	p.mu.Lock()
	p.lastActivity = time.Now()
	p.ledDimmed = false
	p.mu.Unlock()
}

// WakeAllCores brings CPU cores 1..3 online immediately (called before launching SLAM/Nav).
func (p *PowerManager) WakeAllCores() {
	p.Touch()
	p.setCoresOnline(true)
}

func (p *PowerManager) setCoresOnline(all bool) {
	if all {
		// Restore full 1.2 GHz max frequency first, then bring cores 1..3 online
		_ = os.WriteFile("/sys/devices/system/cpu/cpu0/cpufreq/scaling_max_freq", []byte("1200000"), 0644)
		for _, cpu := range []int{1, 2, 3} {
			_ = os.WriteFile(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/online", cpu), []byte("1"), 0644)
			_ = os.WriteFile(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cpufreq/scaling_max_freq", cpu), []byte("1200000"), 0644)
		}
	} else {
		// Offline cores 1..3 and clamp cpu0 to 408 MHz minimum OPP so vdd-core stays at minimum voltage
		for _, cpu := range []int{1, 2, 3} {
			_ = os.WriteFile(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/online", cpu), []byte("0"), 0644)
		}
		_ = os.WriteFile("/sys/devices/system/cpu/cpu0/cpufreq/scaling_max_freq", []byte("408000"), 0644)
	}
	p.mu.Lock()
	p.powerSave = !all
	p.mu.Unlock()
}

func readMaxFreqKHz() int {
	b, err := os.ReadFile("/sys/devices/system/cpu/cpu0/cpufreq/scaling_max_freq")
	if err != nil {
		return 0
	}
	var khz int
	_, _ = fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &khz)
	return khz
}

func countOnlineCores() int {
	n := 1 // cpu0 is always online
	for _, cpu := range []int{1, 2, 3} {
		b, err := os.ReadFile(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/online", cpu))
		if err == nil && strings.TrimSpace(string(b)) == "1" {
			n++
		}
	}
	return n
}

func (p *PowerManager) Start() {
	go p.loop()
}

func (p *PowerManager) loop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		st := p.lcm.Status()
		slamActive := st.RobRunning || st.SLAMRunning || st.NavRunning
		lidarLive := p.lidar.IsRunning()

		if slamActive {
			// Ensure all 4 cores are online whenever SLAM stack is running
			p.mu.RLock()
			ps := p.powerSave
			p.mu.RUnlock()
			if ps {
				p.setCoresOnline(true)
			}

			// Auto-stop SLAM if manual mode is idle for >= 60s, or paused/idle (not lifted!) for >= 5 min
			if st.Mode == "manual" {
				p.mu.RLock()
				manIdle := time.Since(p.lastActivity)
				p.mu.RUnlock()
				if manIdle >= manualIdleTimeout {
					log.Printf("PowerManager: manual SLAM idle for %v -> stopping Lidar/SLAM", manIdle.Round(time.Second))
					p.lcm.StopSLAM()
					p.mu.Lock()
					p.pausedSince = time.Time{}
					p.lastActivity = time.Now()
					p.mu.Unlock()
				}
			} else if st.Mode == "paused" || st.Mode == "idle" {
				p.mu.Lock()
				if p.pausedSince.IsZero() {
					p.pausedSince = time.Now()
				}
				dur := time.Since(p.pausedSince)
				p.mu.Unlock()
				if dur >= slamPausedTimeout {
					log.Printf("PowerManager: SLAM paused for %v -> stopping SLAM for standby", dur.Round(time.Second))
					p.lcm.StopSLAM()
					p.mu.Lock()
					p.pausedSince = time.Time{}
					p.lastActivity = time.Now()
					p.mu.Unlock()
				}
			} else {
				p.mu.Lock()
				p.pausedSince = time.Time{}
				p.lastActivity = time.Now()
				p.mu.Unlock()
			}
			continue
		}

		// Direct / Idle mode
		p.mu.Lock()
		p.pausedSince = time.Time{}
		idle := time.Since(p.lastActivity)
		ps := p.powerSave
		dimmed := p.ledDimmed
		p.mu.Unlock()

		if lidarLive {
			p.Touch()
			if ps {
				p.setCoresOnline(true)
			}
			continue
		}

		// Enter 1-core low-power standby after 30s idle
		if idle >= idlePowerSaveDelay && !ps {
			log.Printf("PowerManager: entering 1-core low-power standby")
			p.setCoresOnline(false)
		}

		// Turn off status LEDs after 2 min idle
		if idle >= idleLedOffDelay && !dimmed {
			_, _ = p.mcu.SendCommand(0x46, []byte{1, 0, 3, 0})
			p.mu.Lock()
			p.ledDimmed = true
			p.mu.Unlock()
		}

		// Off-dock battery auto-power-off after 15 min idle (never on dock or 5V USB!)
		if idle >= offDockAutoOff {
			m := p.mcu.Latest()
			if m != nil {
				onDock := (m.Flags.B35 & 0x10) != 0
				onBattery := m.Voltage >= 9.0
				if onBattery && !onDock {
					log.Printf("PowerManager: idle off-dock on battery for %v -> auto power-off", idle.Round(time.Second))
					p.buttons.PowerOffRobot()
					return
				}
			}
		}
	}
}

func (p *PowerManager) Status() PowerStatus {
	p.mu.RLock()
	ps := p.powerSave
	idle := time.Since(p.lastActivity)
	p.mu.RUnlock()

	st := p.lcm.Status()
	slamActive := st.RobRunning || st.SLAMRunning || st.NavRunning

	autoOffRem := 0
	if !slamActive && !p.lidar.IsRunning() {
		if m := p.mcu.Latest(); m != nil {
			onDock := (m.Flags.B35 & 0x10) != 0
			if m.Voltage >= 9.0 && !onDock {
				rem := int((offDockAutoOff - idle).Seconds())
				if rem < 0 {
					rem = 0
				}
				autoOffRem = rem
			}
		}
	}

	return PowerStatus{
		PowerSave:    ps,
		CoresOnline:  countOnlineCores(),
		MaxFreqKHz:   readMaxFreqKHz(),
		IdleSec:      int(idle.Seconds()),
		AutoOffInSec: autoOffRem,
	}
}
