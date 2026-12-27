# Qihoo 360 S7 – Root & Reverse Engineering

Root access via MaskROM, hardware documentation, and reverse engineering notes for the **Qihoo 360 S7** robot vacuum (Rockchip RK3308).

> **Note:** The root instructions below are intentionally kept separate from the custom OS, MCU protocol, and local webapp in [`docs/`](docs/) and [`webapp/`](webapp/). If you only want root access or a full flash backup, you only need this README.

## Table of Contents

1. [Parts List](#parts-list)
2. [Root via MaskROM](#root-via-maskrom)
3. [Documentation](#documentation)
4. [FAQ](#faq)

## Parts List

- **SoC:** Rockchip RK3308 (Quad-Core ARM Cortex-A35, AArch64)
- **RAM:** 256 MB DDR3
- **NAND Flash:** KIOXIA/Toshiba `TC58NVG0S3HTA00`, SLC (Flash ID `98 f1 80 15 72 16`), [datasheet](https://www.alldatasheet.com/datasheet-pdf/view/1317615/KIOXIA/TC58NVG0S3HTA00.html)
- **Wi-Fi:** Realtek RTL8189FS (SDIO)
- **Bootloader:** U-Boot 2017.09 (`bootdelay=0`)
- **Stock Kernel:** Linux 4.4.132 (AArch64)

## Root via MaskROM

> **Warning:** Flashing a custom `rootfs` overwrites the vendor root filesystem and can brick your robot if done improperly. Always make a backup first and proceed at your own risk.

### Step 1: Locate pin I/O1 on the NAND flash

Pin `I/O1` is pin 29 on the `TC58NVG0S3HTA00` NAND chip (see the datasheet for the full pinout). Below is the pin marked on the mainboard:

![Pin I/O1 location](images/pinout.jpg)

### Step 2: Short I/O1 to GND on power-up

1. Connect `I/O1` to `GND` (for example, using a jumper wire to a grounded screw hole on the board). **Be careful not to touch adjacent pins.**
2. While holding the short, plug a Micro-USB cable from the robot into your PC.
3. Release the short after 1–2 seconds.

A USB device from **Fuzhou Rockchip Electronics Company** (`2207:330e`) should appear (`lsusb`), indicating the SoC is in **MaskROM mode**.

### Step 3: Connect with `rkdeveloptool`

Install [`rkdeveloptool`](https://github.com/rockchip-linux/rkdeveloptool) and verify the device is detected:

```bash
sudo rkdeveloptool ld
```

Expected output:

```text
DevNo=1	Vid=0x2207,Pid=0x330e,LocationID=104	Maskrom
```

### Step 4: Load the MaskROM USB loader into RAM

Use [`loader/rk3308_loader_v2.11.143.bin`](loader/rk3308_loader_v2.11.143.bin) from this repository (built from Rockchip's `rkbin`; see [`loader/LICENSE.txt`](loader/LICENSE.txt)):

```bash
sudo rkdeveloptool db loader/rk3308_loader_v2.11.143.bin
```

You can now inspect the flash chip and GPT partition table:

```bash
sudo rkdeveloptool rfi
sudo rkdeveloptool ppt
```

### Step 5: Back up the NAND storage

Before writing anything, back up the NAND flash to your PC. Note that `rkdeveloptool rl` takes `<start_sector>` and **`<byte_length>`** (not sector count, and it must be a multiple of `512`). For the full 220,672 sectors (`220672 * 512 = 112984064` bytes):

```bash
sudo rkdeveloptool rl 0 112984064 full_backup.img
```

Keep this backup safe and do not share it publicly (it contains device-specific vendor storage, MAC address, and keys).

> **Important caveat (`0xCC` padding & irreversible `rootfs` overwrite):** Depending on the Rockchip FTL state in MaskROM mode, `rkdeveloptool rl` may return `0xCC` bytes for certain partitions (on our unit, `rootfs`, `app`, and `userdata` read as `0xCC` in MaskROM mode). **Verify your dump (`hexdump` / `strings`) before flashing Step 6!** If `rootfs` in your MaskROM dump is `0xCC`, flashing a custom `rootfs` to `0x12000` will **permanently overwrite the stock `rootfs`** without a restorable backup (as happened on our unit; if you want to preserve the stock `rootfs`, boot an initramfs / recovery shell first and dump `/dev/rknand0p6` via `dd`). Once you have a live root shell on the robot, dump all remaining `/dev/rknand0p*` partitions directly via `dd` to obtain complete, FTL-resolved backups (including `07_app.img` and `08_mp3.img`).

### Step 6: Get persistent root / SSH access (`rootfs`)

MaskROM gives you low-level USB flash access, not a running Linux root shell. To gain persistent root/SSH access after rebooting, you have two options:

- **Option A – Patch the stock `rootfs` (likely possible, untested here):** If you obtained a valid, non-`0xCC` dump of the stock `rootfs` (`/dev/rknand0p6`) as described in the caveat above, you can likely keep the stock OS and simply add an SSH server (`dropbear`) / root password or SSH key to it before flashing it back.
- **Option B – Flash a custom `rootfs` (what we did):** Because our MaskROM dump returned `0xCC` for `rootfs` and we could not read the original stock `rootfs`, we replaced it with a minimal custom AArch64 `ext4` root filesystem (Alpine Linux 3.20 with `dropbear` SSH, `wpa_supplicant`, and a serial `getty` on `ttyS2` at `1500000` baud) flashed to the `rootfs` partition (`0x12000`, max size `0x8000` sectors = 16 MiB).

Verify the partition offset with `rkdeveloptool ppt` and ensure your image is smaller than 16 MiB before flashing:

```bash
sudo rkdeveloptool wl 0x12000 rootfs.img
sudo rkdeveloptool rd    # reboot the robot
```

Once booted, connect via SSH over Wi-Fi:

```bash
ssh root@<robot-ip>
```

Change the default password or configure SSH key authentication immediately. See [`docs/usage.md`](docs/usage.md) for details on building and configuring the custom rootfs.

## Documentation

Hardware details, reverse engineering notes, and the local cloud-free software stack:

- [`webapp/`](webapp/) – Self-contained static Go daemon (`s7d`) with embedded modern PWA (live 2D SLAM map, zone cleaning, numbered No-Go zones, custom room labels, manual RC driving with live map, toggleable German voice prompts + custom MP3 upload, Wi-Fi manager + 20 s fallback AP, 1-core Eco standby, and Home Assistant MQTT)
- [`docs/hardware.md`](docs/hardware.md) – SoC, NAND partition layout, serial ports, whitelabel platform, stock `app` overview
- [`docs/mcu-protocol.md`](docs/mcu-protocol.md) – UART protocol between SoC and MCU (`/dev/ttyS0`)
- [`docs/lcm-architecture.md`](docs/lcm-architecture.md) – Stock LCM bus topology (`robControl` / `slam_1_0` / `nav_node`), glibc compat, and Valetudo assessment
- [`docs/pwm.md`](docs/pwm.md) – `pwmchip0` / `pwmchip1` hardware PWM notes
- [`docs/lidar.md`](docs/lidar.md) – Lidar UART (`/dev/ttyS1`) and motor notes
- [`docs/audio-prompts.md`](docs/audio-prompts.md) – Catalog of all 125 stock German voice prompts (`/userdata/mp3`)
- [`docs/usage.md`](docs/usage.md) – Custom Alpine Linux setup, `userdata` storage, and live telemetry dashboard
- [`docs/home-assistant.md`](docs/home-assistant.md) – Built-in MQTT Auto-Discovery setup for Home Assistant

> **Note on completeness & contributions:** Because the original stock `rootfs` (`/dev/rknand0p6`) on our unit was overwritten before we noticed the MaskROM `0xCC` read caveat, the reverse-engineering documentation is not 100% complete regarding the stock rootfs init scripts and system layout. If you have an unmodified dump of the stock `rootfs` (or additional findings), **Pull Requests to expand the documentation are very welcome!** *(Please contribute documentation/notes only — do not upload copyrighted vendor firmware images or device-specific keys.)*

## FAQ

### Why MaskROM instead of interrupting U-Boot?

On many embedded Linux devices you can interrupt U-Boot over UART and add `init=/bin/sh` to `bootargs`. On the 360 S7, the vendor compiled U-Boot with `bootdelay=0`, leaving no window to enter the U-Boot shell. MaskROM lives in the SoC's immutable boot ROM and runs before U-Boot, so vendor firmware cannot disable it.

### Does Valetudo work on the 360 S7?

**No.** Valetudo is a Node.js/V8 application that typically needs ~45–60 MB of flash storage and ~120–180 MB of RAM. The 360 S7 only has **256 MB RAM** total (already shared with Linux, `slam_1_0`, `nav_node`, and `robControl`) and **~31.8 MB** usable `/userdata` storage, and it uses Qihoo's proprietary LCM-based software stack rather than a Valetudo-supported ecosystem.

Instead, the practical cloud-free approach is a lightweight local web/MQTT bridge (~2–4 MB) talking directly to the robot's local LCM bus (`udpm://239.255.76.67:7666`) — see [`docs/lcm-architecture.md`](docs/lcm-architecture.md) for details.
