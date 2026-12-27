package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	apSSID        = "Qihoo-360-S7"
	apPassword    = "360s7local"
	apIP          = "192.168.78.1"
	apFallbackSec = 20
	wpaConfPath   = "/etc/wpa_supplicant/wpa_supplicant.conf"
	wpaAPConfPath = "/tmp/wpa_ap.conf"
)

type SavedNetwork struct {
	ID      int    `json:"id"`
	SSID    string `json:"ssid"`
	Flags   string `json:"flags"`
	Current bool   `json:"current"`
}

type ScannedNetwork struct {
	SSID     string `json:"ssid"`
	Signal   int    `json:"signal"`
	Security string `json:"security"`
}

type WifiStatus struct {
	SSID     string         `json:"ssid"`
	State    string         `json:"state"`
	IP       string         `json:"ip"`
	APMode   bool           `json:"ap_mode"`
	APSSID   string         `json:"ap_ssid"`
	Networks []SavedNetwork `json:"networks"`
}

type WifiManager struct {
	mu       sync.Mutex
	apMode   bool
	dhcpStop chan struct{}
}

func NewWifiManager() *WifiManager {
	return &WifiManager{}
}

func runWpaCli(args ...string) (string, error) {
	full := append([]string{"-i", "wlan0"}, args...)
	out, err := exec.Command("/sbin/wpa_cli", full...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func renewDHCP() {
	b, err := os.ReadFile("/var/run/udhcpc.wlan0.pid")
	if err == nil {
		pid := strings.TrimSpace(string(b))
		if pid != "" {
			_ = exec.Command("kill", "-USR1", pid).Run()
		}
	}
}

func getWlan0IP() string {
	iface, err := net.InterfaceByName("wlan0")
	if err != nil {
		return ""
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil {
			return ipnet.IP.String()
		}
	}
	return ""
}

// StartFallbackMonitor watches wlan0 and starts a local Fallback AP ("Qihoo-360-S7", 192.168.78.1)
// if no Wi-Fi connection is established for 20 consecutive seconds.
func (w *WifiManager) StartFallbackMonitor() {
	go func() {
		// Give initial boot DHCP a brief grace window before counting
		time.Sleep(5 * time.Second)
		var disconnectedSince time.Time
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()

		for range ticker.C {
			w.mu.Lock()
			inAP := w.apMode
			w.mu.Unlock()
			if inAP {
				disconnectedSince = time.Time{}
				continue
			}

			ip := getWlan0IP()
			connected := false
			if ip != "" && ip != apIP {
				if out, err := runWpaCli("status"); err == nil && strings.Contains(out, "wpa_state=COMPLETED") {
					connected = true
				}
			}

			if connected {
				disconnectedSince = time.Time{}
				continue
			}

			if disconnectedSince.IsZero() {
				disconnectedSince = time.Now()
			} else if time.Since(disconnectedSince) >= apFallbackSec*time.Second {
				log.Printf("Wi-Fi disconnected for %ds -> starting Fallback AP (%s @ %s)", apFallbackSec, apSSID, apIP)
				if err := w.StartAPMode(); err != nil {
					log.Printf("Fallback AP start error: %v", err)
				}
				disconnectedSince = time.Time{}
			}
		}
	}()
}

// StartAPMode switches wlan0 to AP mode using wpa_supplicant (mode=2) + built-in Go DHCP server.
func (w *WifiManager) StartAPMode() error {
	w.mu.Lock()
	if w.apMode {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()

	apCfg := fmt.Sprintf(`ctrl_interface=/var/run/wpa_supplicant
ap_scan=2
network={
	ssid="%s"
	mode=2
	frequency=2437
	key_mgmt=WPA-PSK
	psk="%s"
}
`, apSSID, apPassword)
	if err := os.WriteFile(wpaAPConfPath, []byte(apCfg), 0600); err != nil {
		return err
	}

	_ = exec.Command("killall", "udhcpc", "wpa_supplicant").Run()
	time.Sleep(300 * time.Millisecond)
	_ = exec.Command("ip", "addr", "flush", "dev", "wlan0").Run()
	_ = exec.Command("ip", "link", "set", "wlan0", "up").Run()
	_ = exec.Command("ip", "addr", "add", apIP+"/24", "brd", "192.168.78.255", "dev", "wlan0").Run()

	if err := exec.Command("/sbin/wpa_supplicant", "-B", "-i", "wlan0", "-c", wpaAPConfPath).Run(); err != nil {
		return fmt.Errorf("wpa_supplicant AP: %v", err)
	}

	stopCh := make(chan struct{})
	w.mu.Lock()
	w.apMode = true
	w.dhcpStop = stopCh
	w.mu.Unlock()

	go runMinimalDHCPServer(stopCh)
	log.Printf("Fallback AP active: SSID=%s PASS=%s IP=http://%s", apSSID, apPassword, apIP)
	return nil
}

// ExitAPMode stops the Fallback AP + DHCP server and reconnects to saved Wi-Fi networks.
func (w *WifiManager) ExitAPMode() error {
	w.mu.Lock()
	if w.dhcpStop != nil {
		close(w.dhcpStop)
		w.dhcpStop = nil
	}
	w.apMode = false
	w.mu.Unlock()

	_ = exec.Command("killall", "wpa_supplicant", "udhcpc").Run()
	time.Sleep(300 * time.Millisecond)
	_ = exec.Command("ip", "addr", "flush", "dev", "wlan0").Run()
	_ = exec.Command("ip", "link", "set", "wlan0", "up").Run()
	if err := exec.Command("/sbin/wpa_supplicant", "-B", "-i", "wlan0", "-c", wpaConfPath).Run(); err != nil {
		return err
	}
	_ = exec.Command("/sbin/udhcpc", "-i", "wlan0", "-b", "-p", "/var/run/udhcpc.wlan0.pid").Run()
	log.Printf("Exited Fallback AP -> reconnecting to saved Wi-Fi")
	return nil
}

// runMinimalDHCPServer answers DHCP DISCOVER/REQUEST on UDP :67 handing out 192.168.78.10..50.
func runMinimalDHCPServer(stopCh <-chan struct{}) {
	addr := &net.UDPAddr{IP: net.IPv4zero, Port: 67}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		log.Printf("DHCP server listen :67 failed: %v", err)
		return
	}
	defer conn.Close()

	go func() {
		<-stopCh
		_ = conn.Close()
	}()

	serverIP := net.IPv4(192, 168, 78, 1).To4()
	leases := make(map[string]byte)
	nextOctet := byte(10)
	buf := make([]byte, 1500)

	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n < 244 || buf[0] != 1 { // BOOTREQUEST
			continue
		}
		// Check DHCP magic cookie 99.130.83.99
		if buf[236] != 99 || buf[237] != 130 || buf[238] != 83 || buf[239] != 99 {
			continue
		}
		var msgType byte
		for i := 240; i+1 < n; {
			opt := buf[i]
			if opt == 255 {
				break
			}
			if opt == 0 {
				i++
				continue
			}
			olen := int(buf[i+1])
			if i+2+olen > n {
				break
			}
			if opt == 53 && olen >= 1 {
				msgType = buf[i+2]
			}
			i += 2 + olen
		}
		if msgType != 1 && msgType != 3 { // 1=DISCOVER, 3=REQUEST
			continue
		}

		macKey := fmt.Sprintf("%x", buf[28:34])
		oct, ok := leases[macKey]
		if !ok {
			oct = nextOctet
			leases[macKey] = oct
			nextOctet++
			if nextOctet > 50 {
				nextOctet = 10
			}
		}
		clientIP := net.IPv4(192, 168, 78, oct).To4()

		resp := make([]byte, 300)
		resp[0] = 2 // BOOTREPLY
		resp[1] = 1 // Ethernet
		resp[2] = 6 // MAC len
		copy(resp[4:8], buf[4:8])     // xid
		copy(resp[16:20], clientIP)   // yiaddr
		copy(resp[20:24], serverIP)   // siaddr
		copy(resp[28:44], buf[28:44]) // chaddr
		copy(resp[236:240], []byte{99, 130, 83, 99})

		replyType := byte(2) // DHCPOFFER
		if msgType == 3 {
			replyType = 5 // DHCPACK
		}
		p := 240
		opts := []byte{
			53, 1, replyType,
			54, 4, serverIP[0], serverIP[1], serverIP[2], serverIP[3],
			51, 4, 0, 0, 0x0e, 0x10, // 3600s lease
			1, 4, 255, 255, 255, 0, // subnet mask
			3, 4, serverIP[0], serverIP[1], serverIP[2], serverIP[3], // router
			6, 4, serverIP[0], serverIP[1], serverIP[2], serverIP[3], // dns
			255,
		}
		copy(resp[p:], opts)
		respLen := p + len(opts)
		// Broadcast reply on 255.255.255.255:68
		binary.BigEndian.PutUint16(resp[10:12], 0x8000) // broadcast flag
		dst := &net.UDPAddr{IP: net.IPv4bcast, Port: 68}
		_, _ = conn.WriteToUDP(resp[:respLen], dst)
	}
}

func parseSavedFromConfFile() []SavedNetwork {
	raw, err := os.ReadFile(wpaConfPath)
	if err != nil {
		return []SavedNetwork{}
	}
	var nets []SavedNetwork
	id := 0
	for _, line := range strings.Split(string(raw), "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, "ssid=") {
			s := strings.Trim(strings.TrimPrefix(l, "ssid="), "\"")
			nets = append(nets, SavedNetwork{ID: id, SSID: s})
			id++
		}
	}
	return nets
}

func (w *WifiManager) Status() WifiStatus {
	w.mu.Lock()
	inAP := w.apMode
	w.mu.Unlock()

	if inAP {
		return WifiStatus{
			SSID:     apSSID,
			State:    "AP_MODE",
			IP:       apIP,
			APMode:   true,
			APSSID:   apSSID,
			Networks: parseSavedFromConfFile(),
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	st := WifiStatus{Networks: []SavedNetwork{}, APSSID: apSSID}
	if out, err := runWpaCli("status"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			kv := strings.SplitN(line, "=", 2)
			if len(kv) != 2 {
				continue
			}
			switch kv[0] {
			case "ssid":
				st.SSID = kv[1]
			case "wpa_state":
				st.State = kv[1]
			case "ip_address":
				st.IP = kv[1]
			}
		}
	}
	if st.IP == "" {
		st.IP = getWlan0IP()
	}

	if out, err := runWpaCli("list_networks"); err == nil {
		lines := strings.Split(out, "\n")
		for i, line := range lines {
			if i == 0 || strings.TrimSpace(line) == "" {
				continue
			}
			parts := strings.Split(line, "\t")
			if len(parts) < 2 {
				continue
			}
			id, err := strconv.Atoi(strings.TrimSpace(parts[0]))
			if err != nil {
				continue
			}
			flags := ""
			if len(parts) >= 4 {
				flags = strings.TrimSpace(parts[3])
			}
			st.Networks = append(st.Networks, SavedNetwork{
				ID:      id,
				SSID:    parts[1],
				Flags:   flags,
				Current: strings.Contains(flags, "CURRENT"),
			})
		}
	}
	return st
}

func (w *WifiManager) Scan() ([]ScannedNetwork, error) {
	w.mu.Lock()
	inAP := w.apMode
	w.mu.Unlock()
	if inAP {
		return []ScannedNetwork{}, fmt.Errorf("Scan im AP-Modus nicht verfügbar – SSID direkt eintippen")
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	_, _ = runWpaCli("scan")
	time.Sleep(1800 * time.Millisecond)
	out, err := runWpaCli("scan_results")
	if err != nil {
		return nil, err
	}

	best := make(map[string]ScannedNetwork)
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 5 {
			continue
		}
		ssid := strings.TrimSpace(parts[4])
		if ssid == "" || strings.HasPrefix(ssid, "\\x00") {
			continue
		}
		sig, _ := strconv.Atoi(strings.TrimSpace(parts[2]))
		flags := parts[3]
		sec := "Offen"
		if strings.Contains(flags, "WPA2") {
			sec = "WPA2"
		} else if strings.Contains(flags, "WPA") {
			sec = "WPA"
		} else if strings.Contains(flags, "WEP") {
			sec = "WEP"
		}
		if cur, ok := best[ssid]; !ok || sig > cur.Signal {
			best[ssid] = ScannedNetwork{SSID: ssid, Signal: sig, Security: sec}
		}
	}

	res := make([]ScannedNetwork, 0, len(best))
	for _, v := range best {
		res = append(res, v)
	}
	sort.Slice(res, func(i, j int) bool { return res[i].Signal > res[j].Signal })
	return res, nil
}

// AddNetwork adds or updates a Wi-Fi network in wpa_supplicant.conf.
// Works both in normal STA mode (via wpa_cli) and in Fallback AP mode (directly updating wpa_supplicant.conf).
func (w *WifiManager) AddNetwork(ssid, password string, connectNow bool) error {
	ssid = strings.TrimSpace(ssid)
	if ssid == "" {
		return fmt.Errorf("SSID darf nicht leer sein")
	}
	if strings.ContainsAny(ssid, "\"\\\r\n") || strings.ContainsAny(password, "\"\\\r\n") {
		return fmt.Errorf("Ungültige Zeichen (Anführungszeichen/Backslash/Zeilenumbruch)")
	}
	for _, r := range ssid {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("Ungültige Steuerzeichen in SSID")
		}
	}
	for _, r := range password {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("Ungültige Steuerzeichen im Passwort")
		}
	}
	if password != "" && (len(password) < 8 || len(password) > 63) {
		return fmt.Errorf("WPA-Passwort muss 8–63 Zeichen lang sein (oder leer für offenes WLAN)")
	}

	w.mu.Lock()
	inAP := w.apMode
	w.mu.Unlock()

	if inAP {
		// Append network block directly to /etc/wpa_supplicant/wpa_supplicant.conf
		var block string
		if password == "" {
			block = fmt.Sprintf("\nnetwork={\n\tssid=\"%s\"\n\tkey_mgmt=NONE\n\tscan_ssid=1\n\tpriority=10\n}\n", ssid)
		} else {
			block = fmt.Sprintf("\nnetwork={\n\tssid=\"%s\"\n\tpsk=\"%s\"\n\tscan_ssid=1\n\tpriority=10\n}\n", ssid, password)
		}
		f, err := os.OpenFile(wpaConfPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.WriteString(block)
		_ = f.Close()
		if err != nil {
			return err
		}
		if connectNow {
			go func() {
				time.Sleep(500 * time.Millisecond)
				_ = w.ExitAPMode()
			}()
		}
		return nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	netID := -1
	if out, err := runWpaCli("list_networks"); err == nil {
		for i, line := range strings.Split(out, "\n") {
			if i == 0 {
				continue
			}
			parts := strings.Split(line, "\t")
			if len(parts) >= 2 && parts[1] == ssid {
				if id, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil {
					netID = id
					break
				}
			}
		}
	}

	if netID < 0 {
		out, err := runWpaCli("add_network")
		if err != nil {
			return fmt.Errorf("add_network: %v (%s)", err, out)
		}
		id, err := strconv.Atoi(strings.TrimSpace(out))
		if err != nil {
			return fmt.Errorf("add_network parse: %s", out)
		}
		netID = id
	}

	idStr := strconv.Itoa(netID)
	if out, err := runWpaCli("set_network", idStr, "ssid", `"`+ssid+`"`); err != nil || !strings.Contains(out, "OK") {
		return fmt.Errorf("set ssid: %s", out)
	}
	if password == "" {
		if out, err := runWpaCli("set_network", idStr, "key_mgmt", "NONE"); err != nil || !strings.Contains(out, "OK") {
			return fmt.Errorf("set open: %s", out)
		}
	} else {
		if out, err := runWpaCli("set_network", idStr, "psk", `"`+password+`"`); err != nil || !strings.Contains(out, "OK") {
			return fmt.Errorf("set psk: %s", out)
		}
	}
	_, _ = runWpaCli("set_network", idStr, "scan_ssid", "1")
	_, _ = runWpaCli("set_network", idStr, "priority", "10")
	_, _ = runWpaCli("enable_network", idStr)
	if out, err := runWpaCli("save_config"); err != nil || !strings.Contains(out, "OK") {
		return fmt.Errorf("save_config: %s", out)
	}

	if connectNow {
		go func(id string) {
			time.Sleep(400 * time.Millisecond)
			_, _ = runWpaCli("select_network", id)
			time.Sleep(300 * time.Millisecond)
			_, _ = runWpaCli("enable_network", "all")
			_, _ = runWpaCli("save_config")
			time.Sleep(2500 * time.Millisecond)
			renewDHCP()
		}(idStr)
	}

	return nil
}

func (w *WifiManager) SelectNetwork(id int) error {
	w.mu.Lock()
	inAP := w.apMode
	w.mu.Unlock()
	if inAP {
		go func() {
			time.Sleep(300 * time.Millisecond)
			_ = w.ExitAPMode()
		}()
		return nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	idStr := strconv.Itoa(id)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _ = runWpaCli("select_network", idStr)
		time.Sleep(300 * time.Millisecond)
		_, _ = runWpaCli("enable_network", "all")
		_, _ = runWpaCli("save_config")
		time.Sleep(2500 * time.Millisecond)
		renewDHCP()
	}()
	return nil
}

func (w *WifiManager) RemoveNetwork(id int) error {
	w.mu.Lock()
	inAP := w.apMode
	w.mu.Unlock()
	if inAP {
		return fmt.Errorf("Löschen nur im normalen WLAN-Modus verfügbar")
	}

	st := w.Status()
	if len(st.Networks) <= 1 {
		return fmt.Errorf("Das letzte gespeicherte WLAN kann nicht gelöscht werden")
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	idStr := strconv.Itoa(id)
	if out, err := runWpaCli("remove_network", idStr); err != nil || !strings.Contains(out, "OK") {
		return fmt.Errorf("remove_network: %s", out)
	}
	if out, err := runWpaCli("save_config"); err != nil || !strings.Contains(out, "OK") {
		return fmt.Errorf("save_config: %s", out)
	}
	return nil
}
