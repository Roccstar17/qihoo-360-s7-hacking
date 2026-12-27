# Stock Software Architecture (LCM) & Valetudo Feasibility

Analysis of the stock `07_app.img` (`ext2`) partition reveals a clean modular architecture built around **LCM** (*Lightweight Communications and Marshalling*) over local UDP multicast:

```text
LCM_DEFAULT_URL=udpm://239.255.76.67:7666
```

All message schemas are derived from standard **ROS 1** types (`lcm_std_msgs`, `lcm_geometry_msgs`, `lcm_sensor_msgs`, `lcm_nav_msgs`, `lcm_visualization_msgs`).

## Process & Channel Topology

```text
+------------+   basic_sensor, imu,    +----------+   slam_map, hd_map,   +----------+
| robControl |   fusion_sensor,        | slam_1_0 |   inc_map, good_odom, | nav_node |
| (/dev/ttyS0|── error_code,          ─▶(/dev/ttyS1──▶app_rob_pose,      ─▶(planner) |
|  MCU)      |   switch_state          |  Lidar)  |   pointcloud_processed|          |
+-----▲------+                         +----▲-----+                       +----+-----+
      │ ctrl_vel, ctrl_mode,                │ slam_cmd,                        │
      │ peri_ctrl, slow_rate,               │ restore_map,                     │ ctrl_vel,
      │ slam_cmd                            │ designate_area                   │ peri_ctrl
      └─────────────────────────────────────┴──────────────────────────────────┘
                                            ▲
                                            │ clean_mode, slam_cmd, peri_ctrl,
                                            │ designate_area, restore_map
                                   +--------+--------+
                                   | connect (CLOUD) |  <-- replace with local bridge!
                                   +-----------------+
```

### Subscribed Channels per Binary

Extracted from ELF PLT/GOT references to `lcm_subscribe`:

| Process | Subscribed LCM Channels | Key Message Types |
| --- | --- | --- |
| `robControl` | `ctrl_mode`, `ctrl_vel`, `peri_ctrl`, `slam_cmd`, `slow_rate` | `lcm_geometry_msgs::Twist`, `lcm_sensor_msgs::Peripheral`, `lcm_std_msgs::Int8` |
| `slam_1_0` | `basic_sensor`, `designate_area`, `fusion_sensor`, `imu`, `restore_map`, `slam_cmd`, `switch_state` | `lcm_nav_msgs::OccupancyGrid`, `lcm_nav_msgs::Odometry` |
| `nav_node` | `basic_sensor`, `clean_mode`, `designate_area`, `error_code`, `good_odom`, `hd_map`, `inc_map`, `pointcloud_processed`, `slam_cmd` | `lcm_nav_msgs::OccupancyGrid`, `lcm_geometry_msgs::PoseStamped`, `lcm_std_msgs::Int8` |
| `connect` *(cloud)* | `app_rob_pose`, `basic_sensor`, `clean_area`, `error_code`, `hilink_cmd`, `nav_stage`, `slam_cmd`, `slam_map`, `switch_state` | `OccupancyGrid`, `Odometry`, `BasicSensor`, `SwitchState`, `Float32MultiArray` |

The stock partition also includes:
- `cleanmode` – small CLI tool that publishes directly to `clean_mode` and `peri_ctrl` (`Send cleanmode %d`, `setLed`, `updateMCU`).
- `lcm-logger` & `bot-lcm-tunnel` – standard LCM tools to record traffic or tunnel the robot's LCM bus over TCP/Wi-Fi.

## Running Stock SLAM/Nav on Custom Alpine Rootfs (Verified!)

The stock binaries are dynamically linked against glibc (`ld-linux-aarch64.so.1`), whereas our custom Alpine rootfs uses `musl`.

**Verified working setup on Alpine 3.20 (`/userdata/compat/lib` + read-only `/dev/rknand0p7` mounted at `/app`):**

- `glibc 2.39` ARM64 (`ABI: 3.7.0`, compatible with kernel `4.4.132`): `ld-linux-aarch64.so.1`, `libc.so.6`, `libm.so.6`, `libpthread.so.0`, `librt.so.1`, `libdl.so.2`
- `libstdc++.so.6.0.22`, `libgcc_s.so.1` (from `04_recovery.img`)
- `libglib-2.0.so.0`, `libpcre.so.3`, `libzstd.so.1` (symlinked as `libzstd.so.1.3.5`), `libtinyalsa.so.2` (symlinked as `libtinyalsa.so.1`)
- `liblcm.so.1`, `libfirmware.so` (directly from `/app/lib/`)
- Symlinks `/app -> /userdata/app` and `/data -> /userdata/data` (required by `slam_1_0` and `nav_node` for persistent configuration and map files)

With loopback multicast enabled (`ifconfig lo multicast && route add -net 224.0.0.0 netmask 240.0.0.0 dev lo`), launching `robControl`, `slam_1_0`, and `lcm-logger` via `/userdata/compat/lib/ld-linux-aarch64.so.1 --library-path /userdata/compat/lib:/app/lib` runs **completely cloud-free** (no `connect` process):

- `robControl` initializes the MCU (`FW:105`), syncs RTC, calibrates the IMU, and streams `basic_sensor` and `fusion_sensor` over LCM (`udpm://239.255.76.67:7666`).
- `slam_1_0` detects `Model S7`, initializes `EKF2DSimple` and `RobLidar`, spins up the Camsense X1 Lidar on `slam_cmd = [1801]`, and publishes `scan`, `pointcloud_valid`, `pointcloud_processed`, `robot_pose`, and `slam_map` / `inc_map`.
- `nav_node` runs cleanly alongside `robControl` and `slam_1_0` using `libz.so.1.2.11` (71 KB from `04_recovery.img`). Although `DT_NEEDED` lists `libcurl.so.4`, `libssl.so.1.0.0`, and `libcrypto.so.1.0.0`, `nav_node` imports zero symbols from them — symlinking those three names to `libz.so.1` in `/userdata/compat/lib/` satisfies `ld-linux-aarch64.so.1` with zero extra flash usage.

## Verified LCM Wire Formats & Control Commands

| Channel | Type | 64-bit LCM Hash | Wire Format |
| --- | --- | --- | --- |
| `clean_mode`, `charge_ctrl` | `lcm_std_msgs::Int8` | `0x21d34305fdbb4415` | `8B hash + 1B int8` |
| `slam_cmd` | `lcm_std_msgs::Float32MultiArray` | `0xa8a3acc07d7dae39` | `8B hash + 4B int32_be len + len × float32_be` |
| `ctrl_vel` | `lcm_geometry_msgs::Twist` | `0xc52a118464e2bc0f` | `8B hash + 6 × float32_be` (32 B) |
| `peri_ctrl` | `lcm_sensor_msgs::Peripheral` | `0xe69ce63d6d657a1f` | 60 B: `8B hash + 4B seq + 16B stamp (2×int64) + 5B frame_id + 10B fields` (`p[34]`=sideBrush, `p[35]`=mainBrush, `p[36]`=vacuum in `0..10`; `p[37..39]`=LED `-1`) `+ 12B Vector3 + 5B flags` (must be `0`, `p[55]!=0` triggers MCU shutdown/FW update!) |
| `robot_pose`, `lidar_pose` | Marker / Pose | `0x43a69ed7afc061e5` | 122 B; `7 × float32_be` (`x,y,z,qx,qy,qz,qw`) at offset 53 |
| `slam_map`, `hd_map`, `inc_map` | `lcm_nav_msgs::OccupancyGrid` | `0x037d186e62c00858` (wire) / `0xe43578cd567cf5ce` (base) | `Header + MapMetaData + int32_be len + int8[len]` |

### `clean_mode` Values (Extracted from `nav_node` `SetCleanMode`)

| Value | Action |
| --- | --- |
| `11` (`0x0b`) | Start global clean |
| `12` (`0x0c`) | Pause global clean |
| `13` (`0x0d`) | Continue global clean |
| `14` (`0x0e`) | Start global clean with map rebuild (full mapping) |
| `21` / `22` | Start / Pause area clean |
| `31` / `32` | Start / Pause local (spot) clean |
| `41` / `42` | Start / Pause return to dock (`back Charge`) |
| `43` (`0x2b`) | Low-battery return to dock (`Low Power back charge`, triggered automatically by `s7d` at ≤ 20% battery) |
| `90` / `91` / `92` | Smart room division (ordered / unordered / pause) |

### Key `slam_cmd` Values (`Float32MultiArray`)

- `[1000]` — Save current SLAM map to persistent storage (`/userdata/slam/slamdata.v20180803`)
- `[1230]` — Start remote-control SLAM localization (live 2D map without `nav_node` path planner)
- `[1710]` — `BACK_CHARGE_SUCCESS` (published when the robot finishes auto-docking)
- `[1801]` — Start Lidar & SLAM
- `[1802]` — Stop Lidar & SLAM immediately
- `[2000]` — Request full `slam_map` broadcast

All of these are wired directly into the local Go daemon (`s7d`) via `/api/robot/{map,clean,pause,dock,stop}`, `/api/lcm/map`, the Webapp top action bar, and Home Assistant MQTT auto-discovery.

## Valetudo Feasibility Assessment

- **Official on-device Valetudo support: Not realistic.**
  Valetudo is a Node.js/V8 application requiring ~45–60 MB of flash storage and ~120–180 MB of RAM. The Qihoo 360 S7 only has **256 MB RAM** (already shared with Linux + `slam_1_0` + `nav_node` + `robControl`) and **31.8 MB usable `/userdata`** (plus 8 MB `app`).
- **Recommended local cloud-free architecture:**
  1. Run `robControl` + `slam_1_0` + `nav_node` natively using the glibc 2.39 compatibility libraries (never launching `connect`).
  2. Replace `connect` with a lightweight, statically compiled local **Go/C Webapp + MQTT bridge** (~2–4 MB on `/userdata`) that speaks LCM (`udpm://239.255.76.67:7666`) to start/stop cleaning, set fan/brush modes (`peri_ctrl`), stream the live `slam_map` (`OccupancyGrid`) and `app_rob_pose` to a browser, and integrate with Home Assistant via MQTT.
  3. Optionally, `bot-lcm-tunnel` can forward the LCM bus to an external server (e.g. Raspberry Pi) if heavier map processing or third-party integrations are desired.
