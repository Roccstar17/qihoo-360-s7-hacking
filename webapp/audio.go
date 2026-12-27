package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	audioConfigPath  = "/userdata/audio.json"
	customMp3Dir     = "/userdata/custom_mp3"
	maxUploadBytes   = 3 * 1024 * 1024 // 3 MB per file
	minFreeUserdata  = 2 * 1024 * 1024 // keep at least 2 MB free on /userdata
)

type AudioConfig struct {
	VoiceEnabled bool `json:"voice_enabled"`
	Volume       int  `json:"volume"`
}

type AudioStatus struct {
	VoiceEnabled bool `json:"voice_enabled"`
	Volume       int  `json:"volume"`
	CustomCount  int  `json:"custom_count"`
}

type AudioManager struct {
	mp3Dir    string
	customDir string
	mu        sync.Mutex
	cmd       *exec.Cmd
	cfg       AudioConfig
}

func NewAudioManager(mp3Dir string) *AudioManager {
	a := &AudioManager{
		mp3Dir:    mp3Dir,
		customDir: customMp3Dir,
		cfg: AudioConfig{
			VoiceEnabled: true,
			Volume:       70,
		},
	}
	_ = os.MkdirAll(a.customDir, 0755)
	a.loadConfig()
	return a
}

func (a *AudioManager) loadConfig() {
	raw, err := os.ReadFile(audioConfigPath)
	if err != nil {
		return
	}
	var c AudioConfig
	if err := json.Unmarshal(raw, &c); err == nil {
		if c.Volume < 5 {
			c.Volume = 5
		}
		if c.Volume > 100 {
			c.Volume = 100
		}
		a.mu.Lock()
		a.cfg = c
		a.mu.Unlock()
	}
}

func (a *AudioManager) saveConfigLocked() error {
	raw, err := json.MarshalIndent(a.cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(audioConfigPath, raw, 0600)
}

func (a *AudioManager) Status() AudioStatus {
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	return AudioStatus{
		VoiceEnabled: cfg.VoiceEnabled,
		Volume:       cfg.Volume,
		CustomCount:  len(a.ListCustom()),
	}
}

func (a *AudioManager) SetConfig(voiceEnabled *bool, volume *int) (AudioStatus, error) {
	a.mu.Lock()
	prevEnabled := a.cfg.VoiceEnabled
	if voiceEnabled != nil {
		a.cfg.VoiceEnabled = *voiceEnabled
	}
	if volume != nil {
		v := *volume
		if v < 5 {
			v = 5
		}
		if v > 100 {
			v = 100
		}
		a.cfg.Volume = v
	}
	newCfg := a.cfg
	err := a.saveConfigLocked()
	a.mu.Unlock()

	if err == nil && voiceEnabled != nil && *voiceEnabled != prevEnabled {
		if *voiceEnabled {
			go func() { _ = a.Play("Q146.mp3", newCfg.Volume) }() // "Ton an."
		} else {
			a.Stop()
		}
	}
	return a.Status(), err
}

// Announce plays a stock voice prompt asynchronously if automatic voice output is enabled.
func (a *AudioManager) Announce(filename string) {
	a.mu.Lock()
	enabled := a.cfg.VoiceEnabled
	vol := a.cfg.Volume
	a.mu.Unlock()
	if !enabled {
		return
	}
	go func() {
		_ = a.Play(filename, vol)
	}()
}

func listMp3sIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".mp3") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func (a *AudioManager) List() []string {
	return listMp3sIn(a.mp3Dir)
}

func (a *AudioManager) ListCustom() []string {
	return listMp3sIn(a.customDir)
}

func sanitizeMp3Name(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteRune('_')
		}
	}
	clean := strings.Trim(b.String(), "._-")
	if clean == "" {
		return ""
	}
	if !strings.HasSuffix(strings.ToLower(clean), ".mp3") {
		clean += ".mp3"
	}
	return clean
}

func (a *AudioManager) SaveCustom(origName string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("leere Datei")
	}
	if len(data) > maxUploadBytes {
		return "", fmt.Errorf("Datei zu groß (max. 3 MB)")
	}
	clean := sanitizeMp3Name(origName)
	if clean == "" {
		return "", fmt.Errorf("ungültiger Dateiname")
	}
	_ = os.MkdirAll(a.customDir, 0755)

	// Guard NAND free space
	var st syscall.Statfs_t
	if err := syscall.Statfs("/userdata", &st); err == nil {
		freeBytes := uint64(st.Bavail) * uint64(st.Bsize)
		if freeBytes < uint64(len(data))+minFreeUserdata {
			return "", fmt.Errorf("zu wenig Speicher auf /userdata frei (%.1f MB verfügbar)", float64(freeBytes)/(1024*1024))
		}
	}

	full := filepath.Join(a.customDir, clean)
	if err := os.WriteFile(full, data, 0644); err != nil {
		return "", err
	}
	return clean, nil
}

func (a *AudioManager) DeleteCustom(name string) error {
	clean := filepath.Base(strings.TrimPrefix(name, "custom/"))
	if clean == "" || clean == "." || clean == ".." || !strings.HasSuffix(strings.ToLower(clean), ".mp3") {
		return fmt.Errorf("invalid filename")
	}
	return os.Remove(filepath.Join(a.customDir, clean))
}

func (a *AudioManager) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cmd != nil && a.cmd.Process != nil {
		_ = a.cmd.Process.Kill()
		_, _ = a.cmd.Process.Wait()
		a.cmd = nil
	}
}

func (a *AudioManager) Play(filename string, volPct int) error {
	var full string
	if strings.HasPrefix(filename, "custom/") {
		raw := strings.TrimPrefix(filename, "custom/")
		clean := filepath.Base(raw)
		if clean != raw || !strings.HasSuffix(strings.ToLower(clean), ".mp3") {
			return fmt.Errorf("invalid filename")
		}
		full = filepath.Join(a.customDir, clean)
	} else {
		clean := filepath.Base(filename)
		if clean != filename || !strings.HasSuffix(strings.ToLower(clean), ".mp3") {
			return fmt.Errorf("invalid filename")
		}
		full = filepath.Join(a.mp3Dir, clean)
		if _, err := os.Stat(full); err != nil {
			// Fallback: also allow playing a custom MP3 by bare filename
			alt := filepath.Join(a.customDir, clean)
			if _, err2 := os.Stat(alt); err2 == nil {
				full = alt
			} else {
				return err
			}
		}
	}
	if _, err := os.Stat(full); err != nil {
		return err
	}
	if volPct < 0 {
		a.mu.Lock()
		volPct = a.cfg.Volume
		a.mu.Unlock()
	}
	if volPct > 100 {
		volPct = 100
	}
	// Perceptual curve mapped to mpg123 digital scale (0..32768) so speaker volume
	// responds smoothly regardless of LINEOUT vs HPOUT hardware routing.
	scale := int(math.Round(32768.0 * math.Pow(float64(volPct)/100.0, 1.7)))
	if volPct > 0 && scale < 400 {
		scale = 400
	}

	a.Stop()

	env := append(os.Environ(),
		"LD_LIBRARY_PATH=/userdata/audio/lib",
		"ALSA_CONFIG_DIR=/userdata/audio/share/alsa",
		"MPG123_MODDIR=/userdata/audio/lib/mpg123",
	)

	cmd := exec.Command("/userdata/audio/bin/mpg123", "-q", "-o", "alsa", "-a", "hw:0,0", "-f", fmt.Sprintf("%d", scale), full)
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return err
	}

	a.mu.Lock()
	a.cmd = cmd
	a.mu.Unlock()

	// Unmute rk3308-acodec DAC stages while PCM stream is open
	go func(c *exec.Cmd) {
		time.Sleep(140 * time.Millisecond)
		sets := [][2]string{
			{"numid=45", "1"},
			{"numid=46", "1"},
			{"numid=41", "3"},
			{"numid=42", "3"},
			{"numid=43", "28"},
			{"numid=44", "28"},
		}
		for _, s := range sets {
			mx := exec.Command("/userdata/audio/bin/amixer", "cset", s[0], s[1])
			mx.Env = env
			_ = mx.Run()
		}
		_ = c.Wait()
	}(cmd)

	return nil
}
