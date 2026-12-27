package main

import (
	"encoding/binary"
	"math"
	"sync"
	"time"
)

type LidarPoint struct {
	Angle float64 `json:"a"`
	Dist  uint16  `json:"d"`
	Qual  uint8   `json:"q"`
}

type LidarSnapshot struct {
	Running   bool         `json:"running"`
	RPM       float64      `json:"rpm"`
	Count     int          `json:"count"`
	Points    []LidarPoint `json:"points"`
	UpdatedAt int64        `json:"updated_at"`
}

type LidarManager struct {
	devPath  string
	mu       sync.RWMutex
	running  bool
	stopCh   chan struct{}
	lastPing time.Time
	snapshot LidarSnapshot
}

func NewLidarManager(devPath string) *LidarManager {
	return &LidarManager{
		devPath: devPath,
		snapshot: LidarSnapshot{
			Points: []LidarPoint{},
		},
	}
}

func setGPIO14(on bool) {
	setGPIOOutput(14, on)
}

func (l *LidarManager) Touch() {
	l.mu.Lock()
	l.lastPing = time.Now()
	l.mu.Unlock()
}

func (l *LidarManager) StartLive() {
	l.mu.Lock()
	l.lastPing = time.Now()
	if l.running {
		l.mu.Unlock()
		return
	}
	l.running = true
	l.stopCh = make(chan struct{})
	stopCh := l.stopCh
	l.mu.Unlock()

	go l.runLoop(stopCh)
}

func (l *LidarManager) StopLive() {
	l.mu.Lock()
	if !l.running {
		l.mu.Unlock()
		return
	}
	l.running = false
	close(l.stopCh)
	l.snapshot.Running = false
	l.mu.Unlock()
	setGPIO14(false)
}

func (l *LidarManager) SingleScan() LidarSnapshot {
	wasRunning := l.IsRunning()
	if !wasRunning {
		l.StartLive()
		time.Sleep(2200 * time.Millisecond)
		snap := l.Snapshot()
		l.StopLive()
		snap.Running = false
		return snap
	}
	return l.Snapshot()
}

func (l *LidarManager) IsRunning() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.running
}

func (l *LidarManager) Snapshot() LidarSnapshot {
	l.mu.RLock()
	defer l.mu.RUnlock()
	cp := l.snapshot
	cp.Running = l.running
	return cp
}

func (l *LidarManager) runLoop(stopCh chan struct{}) {
	setGPIO14(true)
	defer setGPIO14(false)

	f, err := openSerial115200(l.devPath)
	if err != nil {
		l.StopLive()
		return
	}
	defer f.Close()

	// Watchdog: close serial fd on stopCh or 45s idle
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				_ = f.Close()
				return
			case <-ticker.C:
				l.mu.RLock()
				idle := time.Since(l.lastPing)
				l.mu.RUnlock()
				if idle > 45*time.Second {
					l.StopLive()
					_ = f.Close()
					return
				}
			}
		}
	}()

	// 360-degree bucketed ring (0.5 deg buckets = 720 slots) for clean flicker-free radar
	const buckets = 720
	var ring [buckets]LidarPoint
	var ringTime [buckets]time.Time
	var ringHas [buckets]bool

	raw := make([]byte, 512)
	acc := make([]byte, 0, 1024)
	lastPublish := time.Now()
	var rpm float64

	for {
		n, err := f.Read(raw)
		if err != nil {
			return
		}
		acc = append(acc, raw[:n]...)

		for len(acc) >= 36 {
			if acc[0] != 0x55 || acc[1] != 0xaa || acc[2] != 0x03 || acc[3] != 0x08 {
				acc = acc[1:]
				continue
			}
			pkt := acc[:36]
			acc = acc[36:]

			spd := binary.LittleEndian.Uint16(pkt[4:6])
			saRaw := binary.LittleEndian.Uint16(pkt[6:8])
			eaRaw := binary.LittleEndian.Uint16(pkt[32:34])
			rpm = math.Round((float64(spd)/64.0)*10) / 10

			sa := float64(int(saRaw)-0xa000) / 64.0
			ea := float64(int(eaRaw)-0xa000) / 64.0
			if ea < sa {
				ea += 360.0
			}
			now := time.Now()
			for s := 0; s < 8; s++ {
				off := 8 + s*3
				d := binary.LittleEndian.Uint16(pkt[off : off+2])
				q := pkt[off+2]
				ang := sa + (ea-sa)*float64(s)/7.0
				for ang < 0 {
					ang += 360.0
				}
				for ang >= 360.0 {
					ang -= 360.0
				}
				bIdx := int(ang*2.0) % buckets
				if d > 30 && d < 12000 && q > 0 {
					ring[bIdx] = LidarPoint{
						Angle: math.Round(ang*10) / 10,
						Dist:  d,
						Qual:  q,
					}
					ringTime[bIdx] = now
					ringHas[bIdx] = true
				}
			}
		}

		if time.Since(lastPublish) >= 180*time.Millisecond {
			lastPublish = time.Now()
			cutoff := lastPublish.Add(-700 * time.Millisecond)
			pts := make([]LidarPoint, 0, 400)
			for i := 0; i < buckets; i++ {
				if ringHas[i] && ringTime[i].After(cutoff) {
					pts = append(pts, ring[i])
				}
			}
			l.mu.Lock()
			l.snapshot = LidarSnapshot{
				Running:   l.running,
				RPM:       rpm,
				Count:     len(pts),
				Points:    pts,
				UpdatedAt: lastPublish.UnixMilli(),
			}
			l.mu.Unlock()
		}
	}
}
