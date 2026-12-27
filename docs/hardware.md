# Hardware & Partition Layout

## Core Specifications

| Component | Details |
| --- | --- |
| **SoC** | Rockchip RK3308 (Quad-Core ARM Cortex-A35, AArch64) |
| **RAM** | 256 MB DDR3 @ 589 MHz |
| **NAND Flash** | KIOXIA/Toshiba `TC58NVG0S3HTA00`, SLC, 128 MB raw / ~107.7 MB usable (`220672` × 512-byte sectors), Flash ID `98 f1 80 15 72 16`, 16-bit ECC |
| **Wi-Fi** | Realtek RTL8189FS (SDIO on `dwmmc@ff4a0000`) |
| **Lidar** | Camsense X1 (`HC_LIDAR`), `/dev/ttyS1` @ `115200` baud, enabled via `GPIO 14` |
| **Audio Codec** | Internal `rk3308-acodec` (`ff560000.acodec`, ALSA `hw:0,0`) |
| **Bootloader** | U-Boot 2017.09 (`bootdelay=0`, Rockchip `rknand` FTL) |
| **Kernel** | Linux `4.4.132` (`#22 SMP PREEMPT`, AArch64) |

## NAND GPT Partition Layout

Reported by `rkdeveloptool ppt` and U-Boot:

| # | Name | Start LBA | Size (Sectors) | Size (Bytes) | Notes |
| --- | --- | --- | --- | --- | --- |
| 0 | `uboot` | `0x2000` | `0x2000` | 4 MiB | U-Boot binary |
| 1 | `trust` | `0x4000` | `0x2000` | 4 MiB | ARM Trusted Firmware (BL31) |
| 2 | `misc` | `0x6000` | `0x800` | 1 MiB | Boot/recovery flags |
| 3 | `recovery` | `0x6800` | `0x6800` | 13 MiB | Android boot image + recovery ramdisk |
| 4 | `boot` | `0xd000` | `0x5000` | 10 MiB | Kernel (`4.4.132`) + DTB (`ramdisk=0`) |
| 5 | `rootfs` | `0x12000` | `0x8000` | 16 MiB | Stock: read-only SquashFS; Custom: `ext4` (no journal) |
| 6 | `app` | `0x1a000` | `0x4000` | 8 MiB | `ext2` – stock robot application binaries |
| 7 | `mp3` | `0x1e000` | `0x6800` | 13 MiB | `ext2` – stock voice prompts (`Q003.mp3`, …) |
| 8 | `userdata` | `0x24800` | `0x115df` | ~34.7 MiB | Persistent writable storage (`/userdata`) |

Under Linux, these map to `/dev/rknand0p1` through `/dev/rknand0p9`.

## Serial Interfaces (UART)

| Device | MMIO | DT Status | Purpose |
| --- | --- | --- | --- |
| `/dev/ttyS0` | `0xff0a0000` | `okay` | **MCU communication** (`115200` baud, 8N1) |
| `/dev/ttyS1` | `0xff0b0000` | `okay` | **Camsense X1 Lidar** (`115200` baud, 8N1) |
| `/dev/ttyS2` | `0xff0c0000` | `okay` | **Linux / U-Boot console** (`1500000` baud, 8N1) |
| `/dev/ttyS3` | `0xff0d0000` | `disabled` | Disabled |
| `/dev/ttyS4` | `0xff0e0000` | `okay` | Pin conflict with `uart1` (`gpio1-25`) during boot |

## GPIO & Audio Map

| GPIO / Device | Direction | Function |
| --- | --- | --- |
| `gpio-1` (`hp-ctl`) | `out` | Audio headphone amplifier control |
| `gpio-2` (`reset`) | `out` | System / peripheral reset (`hi`) |
| `gpio-5` (`spk-ctl`) | `out` | Speaker amplifier enable (driven `hi` automatically by `rk3308-acodec` during playback) |
| `gpio-6`, `gpio-7` | `in` | Charge contact / adapter detection (`robControl` `getChargeStatus`) |
| `gpio-14` (`gpio0_b6`) | `out` | **Lidar power & motor enable** (`1` = on, `0` = off) |
| `gpio-20` (`gpio0_c4`) | `out` | **MCU power / reset** (`robControl` `setCtrlPwrEn`) |
| `gpio-66` (`gpio2_a2`) | `out` | **Mainboard power-off** (`robControl` `setPowerOff`) |
| `gpio-67` (`key-home`) | `in` | Home / Dock button (`input3`) |
| `gpio-78` (`key-pwr`) | `in` | Power / Clean button (`input2`) |

**Audio Playback (`rk3308-acodec`):** Accessible via ALSA `hw:0,0` (`pcmC0D0p`); verified working over 5 V Micro-USB (no battery required). Note that the Rockchip 4.4 `rk3308-acodec` driver resets DAC mixer gains to `0` whenever `pcmC0D0p` closes; `DAC HPMIX Left/Right Volume` (`numid=45,46` = `1`), `DAC LINEOUT Left/Right Volume` (`numid=41,42` = `3`), and `DAC HPOUT Left/Right Volume` (`numid=43,44` = `18..30`) must be set **while** the PCM stream is open.

## Stock Firmware Architecture (`07_app.img`) & Whitelabel Platform

The `genInfo` binary (`libfirmware.so`) reveals a shared whitelabel platform across:

- `360_CleanRobot_S5`, `S7`, `T9`, `X9`, `H9`, `H2`, `H8`, `X80`, `X80P`
- `SwitchBot_Robot_Vacuum`, `Lnv_CleanRobot_X1` (Lenovo), `Yun_CleanRobot_Y1`

In the stock firmware (`robotRun.sh`), four main processes communicate locally via **LCM** (`LCM_DEFAULT_URL=udpm://239.255.76.67:7666`) using ROS-1-derived message schemas:

- `robControl` – MCU bridge (`/dev/ttyS0`); subscribes to `lcm_geometry_msgs::Twist` and `lcm_sensor_msgs::Peripheral`, publishes `lcm_nav_msgs::Odometry` and `lcm_sensor_msgs::ImuWithOdom`
- `slam_1_0` – Lidar SLAM (`/dev/ttyS1`); publishes `lcm_nav_msgs::OccupancyGrid` (map) and pose
- `nav_node` – Path planner (`cleaner.ini`: `ROBOT_RADIUS=0.175`, `WHEEL_BASE=0.26`)
- `connect` – Cloud bridge (`RobotBase::RobotIO`); replaced on our custom firmware by the local Go web/MQTT daemon (`s7d`) speaking LCM directly
