# Lidar (`/dev/ttyS1`)

The 360 S7 uses a **Camsense X1** (`HC_LIDAR` in `slam_1_0`) laser distance scanner connected to `/dev/ttyS1` and controlled by a single GPIO pin. It works even when the robot is powered solely via 5 V Micro-USB.

## Hardware & Enable Sequence

- **UART:** `/dev/ttyS1` (`serial@ff0b0000`), **`115200` baud, 8N1, raw**
- **Enable / Motor GPIO:** **`GPIO 14`** (`gpio0_b6`, hardcoded in `slam_1_0` `hl::hal::Gpio::Gpio()`)
- **Note on `byte[35]` bit 2 (`0x04`):** Initially suspected to be a Lidar turret bumper, live hardware verification confirmed that `0x41` `byte[35]` bit 2 (`0x04`) is actually the **wheel-drop / robot-lifted switch**.

To start and stop the Lidar from Linux:

```sh
# Enable Lidar motor & laser
echo 14 > /sys/class/gpio/export 2>/dev/null
echo out > /sys/class/gpio/gpio14/direction
echo 1 > /sys/class/gpio/gpio14/value

# Read raw frames at 115200 baud
stty -F /dev/ttyS1 115200 raw -echo

# Stop Lidar
echo 0 > /sys/class/gpio/gpio14/value
```

After ~1.5 seconds of spin-up, the turret stabilizes at **~260–300 RPM** (`~4.5–5 Hz`).

## Packet Format (Camsense X1 – 36 Bytes)

The Lidar streams continuous **36-byte little-endian frames**:

```text
+------+------+------+------+---------+-------------+-------------------+-----------+--------+
| 0x55 | 0xAA | 0x03 | 0x08 | Speed   | StartAngle  | 8 × Sample (24 B) | EndAngle  | CRC16  |
+------+------+------+------+---------+-------------+-------------------+-----------+--------+
  0      1      2      3      4..5      6..7          8..31               32..33      34..35
```

- **Header:** `0x55 0xAA 0x03 0x08` (`0x08` = 8 measurements per frame)
- **Speed (`uint16_le` at `4..5`):** `RPM = speed / 64.0`
- **StartAngle (`uint16_le` at `6..7`):** `start_deg = (start_raw - 0xA000) / 64.0`
- **Samples (`8 × 3` bytes at `8..31`):**
  - `dist_mm` (`uint16_le`): Distance in millimeters (`0x8000` / `quality == 0` indicates an invalid/out-of-range ray)
  - `quality` (`uint8`): Signal intensity / quality
- **EndAngle (`uint16_le` at `32..33`):** `end_deg = (end_raw - 0xA000) / 64.0`
  - Interpolate sample `i` (`0..7`): `angle_i = start_deg + ((end_deg - start_deg) % 360) * i / 7.0`
- **CRC16 (`uint16_le` at `34..35`):** Frame checksum
