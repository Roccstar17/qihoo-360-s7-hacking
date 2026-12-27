# Custom OS & Usage Notes

## Custom Rootfs (Alpine Linux 3.20 AArch64)

The stock kernel (`4.4.132`) has `ext2` and `ext4` built in and includes Rockchip's proprietary `rknand` FTL driver as well as Realtek RTL8189FS Wi-Fi support, so keeping the stock `boot` partition (`05_boot.img`) lets a custom userspace boot directly.

- **Base:** Alpine Linux 3.20 `aarch64` minirootfs + `dropbear` + `wpa_supplicant`
- **Filesystem:** `ext4` without journal (`mkfs.ext4 -m 0 -O ^has_journal`), 15 MiB (fits in the 16 MiB `rootfs` partition at `0x12000`)
- **Init (`/etc/inittab`):** BusyBox `init` running `/etc/init.d/rcS` and `getty -L 1500000 ttyS2 vt100`
- **Networking:** `wpa_supplicant` + `udhcpc` on `wlan0`
- **SSH:** `dropbear -R`

> **Security:** Change the default `root` password (`passwd`) or switch to SSH key authentication once the robot is connected to your Wi-Fi.

## Persistent Storage & Audio (`/userdata`)

- `/dev/rknand0p9` (`userdata`, ~31.8 MiB) is formatted as `ext4` (without journal) and mounted at `/userdata` in `/etc/init.d/rcS`.
- `/dev/rknand0p7` (`app`, ~7.7 MiB) is mounted read-only at `/userdata/app` (symlinked at `/app`), and `/data` is symlinked to `/userdata/data`.
- `/dev/rknand0p8` (`mp3`, ~12.9 MiB) is mounted read-only at `/userdata/mp3`, preserving all 125 stock German voice prompts (`Q003.mp3`, …; see [`audio-prompts.md`](audio-prompts.md)). Custom uploaded MP3s are stored separately in `/userdata/custom_mp3/`.
- High-frequency runtime logs (`robControl`'s `/userdata/control`) are symlinked to `/tmp/control` (`tmpfs` in RAM) to prevent unnecessary SLC NAND wear.
- Lightweight ALSA utilities (`amixer`, `aplay`) and `mpg123` live in `/userdata/audio/` and initialize `rk3308-acodec` (`hw:0,0`) mixer levels at boot via `/userdata/audio/init_audio.sh`.

## Full Live Backup via SSH

Once booted into the custom rootfs, dump all FTL-resolved NAND partitions directly from `/dev/rknand0p*` (avoiding the `0xCC` MaskROM read issue):

```bash
ssh root@<robot-ip> "dd if=/dev/rknand0p7 bs=64k" > 07_app.img
```

## Local Control Webapp (`s7d` – Port 80 & 8080)

The robot runs a single statically compiled Go ARM64 daemon ([`webapp/`](../webapp/), ~5.7 MB at `/userdata/bin/s7d`, zero external dependencies) with an embedded modern PWA reachable at **`http://<robot-ip>/`** (and `:8080`), hardened against DNS rebinding, CSRF, XSS, and LAN UDP spoofing:

- **Full Local SLAM & Navigation (`/api/robot/{map,clean,pause,resume,dock,fan,stop,zone_clean}`):** Drives the stock `robControl` + `slam_1_0` + `nav_node` stack over local LCM (`udpm://239.255.76.67:7666`) with persistent 2D map storage (`/userdata/slam/slamdata.v20180803` & `/userdata/last_map.json`), rectangular zone cleaning, numbered No-Go zones (`#1, #2, …`), custom room labels, and automatic return-to-dock shutdown (`BACK_CHARGE_SUCCESS`).
- **Manual RC Control with Live 2D Map (`/api/manual/{start,drive,brushes}`):** Runs `robControl` + `slam_1_0` in remote-control localization mode (`slam_cmd 1230`, without `nav_node` brake overrides) with 10 Hz D-Pad/WASD hold-to-drive (`10–40 cm/s`) and brush/suction toggles.
- **Voice Prompts & Custom MP3 Upload (`/api/audio/{list,config,play,stop,upload,delete}`):** Toggleable automatic German voice announcements (persisted in `/userdata/audio.json`), perceptual digital volume scaling (`mpg123 -f`), and browser upload/playback/deletion of custom `.mp3` files.
- **Wi-Fi Manager & 20 s Fallback AP (`/api/wifi/{status,scan,add,select,remove,exit_ap}`):** Manage saved networks and scan from the UI; if Wi-Fi is lost for 20 seconds, `s7d` automatically brings up a WPA2 access point (`Qihoo-360-S7` / `360s7local` at `http://192.168.78.1`) with a built-in pure-Go DHCP server.
- **Hardware Buttons & Eco Power Management:** Monitors `key-pwr` (short press = start/pause/resume; ≥ 2.5 s hold = clean hardware power-off via `GPIO 20` & `GPIO 66`) and `key-home` (dock/pause). Enters **1-core 408 MHz Eco standby** after 30 s idle, dims LEDs after 2 min, auto-stops idle manual/paused Lidar & SLAM, and auto-powers off after 15 min idle off-dock on battery.
- **Home Assistant / MQTT Auto-Discovery (`/api/mqtt/config`):** Built-in pure-Go MQTT 3.1.1 client (persisted with `0600` permissions in `/userdata/mqtt.json`; password masked on API reads). Registers a `vacuum` entity, live sensors, binary sensors, and buttons automatically (see [`home-assistant.md`](home-assistant.md)).

Build from source on any Linux PC:

```bash
cd webapp
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -ldflags="-s -w" -o s7d .
```
