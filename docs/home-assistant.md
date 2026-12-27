# Home Assistant Integration (MQTT Auto-Discovery)

The local Go daemon (`s7d`) includes a built-in, zero-dependency **MQTT 3.1.1** client with **Home Assistant Auto-Discovery** — no cloud, no add-ons, and no manual YAML required.

## Prerequisites

1. A running **Home Assistant** instance on the same local network.
2. An **MQTT broker** (e.g. the official *Mosquitto broker* add-on in Home Assistant) with the **MQTT integration** enabled in Home Assistant (*Settings → Devices & Services → MQTT*).

## Setup (30 seconds)

1. Open the robot's Webapp in your browser:
   ```text
   http://<robot-ip>/
   ```
2. Open **Settings (⚙️) → Home Assistant (MQTT)**.
3. Check **MQTT / Home Assistant aktivieren**.
4. Enter your broker address as `host:port` (for example `192.168.178.10:1883`), plus your MQTT username/password if your broker requires authentication.
5. Keep the default topic prefix (`qihoo360s7`) or choose your own.
6. Click **Speichern & Verbinden**.

Configuration is persisted on the robot at `/userdata/mqtt.json`. Once the status badge turns green (**Verbunden**), a new device **Qihoo 360 S7** automatically appears in Home Assistant under *Settings → Devices & Services → MQTT*.

## Automatically Created Entities

| Entity Type | Name | Description / Control |
| --- | --- | --- |
| `vacuum` | **360 S7 Staubsauger** | Start cleaning, Pause, Stop, Return to dock, Locate (plays `Q045.mp3` "Hier bin ich."), Fan speed (`off`, `quiet`, `standard`, `turbo`) |
| `sensor` | **Spannung** | Live MCU battery voltage (`V`, `byte[37] / 10.0`) |
| `sensor` | **WLAN Signal** | Wi-Fi RSSI (`dBm`) |
| `sensor` | **Lidar RPM** | Current Camsense X1 rotation speed (`RPM`) |
| `sensor` | **Uptime** | System uptime (`s`) |
| `binary_sensor` | **Bumper Links / Rechts** | Mechanical front bumper switches |
| `binary_sensor` | **Angehoben (Rad-Schalter)** | Wheel-drop / robot lifted detection (`b35 & 0x04`) |
| `binary_sensor` | **Staubbehälter fehlt** | Dustbin removal detection (`(b36 & 0x04) == 0`) |
| `button` | **Lidar Einzel-Scan** | Triggers a single 360° Lidar scan |
| `button` | **Sprachansage (Finden)** | Plays `Q045.mp3` ("Hier bin ich.") via onboard speaker |
| `button` | **Not-Aus** | Immediately stops SLAM, motors, brushes, fan, and Lidar |

## MQTT Topics Reference

Assuming the default prefix `qihoo360s7`:

- **Availability:** `qihoo360s7/status` (`online` / `offline`, LWT retained)
- **Telemetry JSON (every 3 s):** `qihoo360s7/state` (`state`: `idle`, `cleaning`, `paused`, `returning`, `docked`)
- **Commands:**
  - `qihoo360s7/cmd/vacuum`: `start`, `map`, `pause`, `stop`, `return_home`, `locate`
  - `qihoo360s7/cmd/fan_speed`: `off`, `quiet`, `standard`, `turbo`
  - `qihoo360s7/cmd/lidar`: `scan`, `start`, `stop`
  - `qihoo360s7/cmd/audio`: `<filename.mp3>` or `stop`
  - `qihoo360s7/cmd/led`: `<type>,<b1>,<b2>` (e.g. `1,1,1`)

## Security Note

If you want to lock down SSH after setup, install your SSH public key in `/root/.ssh/authorized_keys` and disable Dropbear password logins (`dropbear -R -s`) in `/etc/init.d/rcS`, or change the default `root` password via `passwd`.
