# MCU Serial Protocol (`/dev/ttyS0`)

The main RK3308 SoC communicates with the low-level microcontroller (MCU) over `/dev/ttyS0` at **115200 baud, 8N1, raw**.

- **MCU Power / Reset GPIO:** `GPIO 20` (`gpio0_c4`). In `robControl` (`poweronMCU` / `rebootMCU`), driving `gpio20` low for `20 ms` and back high resets the MCU.

## Packet Framing

The protocol uses **two different frame headers and checksum rules** depending on direction:

### SoC → MCU (`0xFF 0xFE`)

```text
+------+------+------+------+------------------+----------+
| 0xFF | 0xFE | Cmd  | Len  | Payload (Len B)  | Checksum |
+------+------+------+------+------------------+----------+
```

- **Checksum:** Plain XOR of all preceding bytes (verified live against the MCU):

```python
csum = (0xFF ^ 0xFE ^ cmd ^ len(payload) ^ xor_all(payload)) & 0xFF
```

### MCU → SoC (`0x5A 0xA5`)

```text
+------+------+------+------+------------------+----------+
| 0x5A | 0xA5 | Type | Len  | Payload (Len B)  | Checksum |
+------+------+------+------+------------------+----------+
```

- **Checksum:** Bitwise NOT of the XOR of `Type`, `Len`, and `Payload`:

```python
csum = (~(ptype ^ plen ^ xor_all(payload))) & 0xFF
```

## MCU Commands (`MiniCarDriverSerialImpl` from `robControl`)

| Cmd | Method | Len | Payload & Response Details |
| --- | --- | --- | --- |
| `0x40` | `requestDeviceInfo()` | `0` | Replies with `0x40` (16 B, e.g. `\x00\x00i\x00ZE85554\x0bN265`) |
| `0x42` | `setWheelSpeed(left, right, flag)` | `3` | `[0]=int8(left_mps * 100)` (cm/s), `[1]=int8(right_mps * 100)` (cm/s), `[2]=flag` (no ACK) |
| `0x43` | `setVacuumSpeed(speed, mode)` | `2` | `[0]=speed`, `[1]=mode` (no ACK) |
| `0x44` | `setSideBrushSpeed(speed, mode)` | `2` | `[0]=speed`, `[1]=mode` |
| `0x45` | `setMainBrushSpeed(speed)` | `2` | `[0]=speed`, `[1]=0x00` |
| `0x46` | `setLedMode(type, mode, color)` | `4` | `[0]=type`, `[1]=mode`, `[2]=color`, `[3]=0x00` (fire-and-forget, no ACK) |
| `0x47` | `requestRTCDate()` / `setRTCTime()` | `8` | `[0]=0x00` to read, `[0]=0x01` to write; replies with `0x47` (8 B RTC fields) |
| `0x48` | `responseErrCode(code)` | `1` | Acknowledge MCU `0x48` error packet |
| `0x49` | `sendEdgeThreshold(...)` | `4` | Set cliff sensor thresholds |
| `0x4A` | `setCtrlPeripheral(val)` | `1` | Enable/disable peripherals (`[0]=0x01` replies with `0x4A`, payload `01`) |
| `0x4B` | `sendEdgeHardwareParm(val)` | `1` | Edge sensor hardware parameter |
| `0x4C` | `setCtrlFloatingCharge(val)` | `1` | Trickle/floating charge control |
| `0x4D` | `setCtrlDormant(val)` | `1` | Enter/exit dormant sleep mode |
| `0x4E` | `setCtrlBackCharge(val)` | `1` | Back-charge / dock mode control |
| `0x6B` | `setMotorPID(...)` | `6` | Set wheel motor PID parameters |

## Telemetry Stream (`0x41`, MCU → SoC)

- **Length:** `0x26` (38 bytes payload, 43 bytes total frame)
- **Complete field map** (decoded from `robControl` `publishOdomProc` and verified live):

| Offset | Size | Type | Meaning |
| --- | --- | --- | --- |
| `0` | 1 | `uint8` | Status / timer tick |
| `1` | 1 | `uint8` | Incrementing sequence counter (`0x00`–`0xFF`) |
| `2..3` | 2 | `uint16_le` | Internal counter / status |
| `4..9` | 6 | `3 × int16_le` | IMU Accelerometer `X, Y, Z` (Z ≈ `+8000` at 1g rest) |
| `10..15` | 6 | `3 × int16_le` | IMU Gyroscope `X, Y, Z` |
| `16..17` | 2 | `uint16_le` | Internal ADC / current value |
| `18..19` | 2 | `int16_le` | **Left wheel speed in `mm/s`** (`robControl` divides by `1000.0` for `m/s`) |
| `20..21` | 2 | `int16_le` | **Right wheel speed in `mm/s`** (`robControl` divides by `1000.0` for `m/s`) |
| `22..23` | 2 | `int16_le` | **Wall IR sensor** (`wallSensor` distance value) |
| `24` | 1 | `uint8` | **Left wheel motor current** (`leftCurrent`) |
| `25` | 1 | `uint8` | **Right wheel motor current** (`rightCurrent`) |
| `26` | 1 | `uint8` | **Side brush motor current** (`sideBrush current`) |
| `27` | 1 | `uint8` | **Main brush motor current** (`mainBrush current`) |
| `28..31` | 4 | `4 × uint8` | **4× Cliff sensors** `[left, left_center, right_center, right]` (`~10` on desk, `~250` over drop) |
| `32` | 1 | `uint8` | Constant / nominal threshold (`150`) |
| `33..34` | 2 | `2 × uint8` | **Dock IR beacon receivers** `[left/front, right/back]` |
| `35` | 1 | `uint8` | **Bumper & switch bitmask:** `bit 0` = Bumper L, `bit 1` = Bumper R, `bit 2` (`0x04`) = Wheel-drop / lifted switch (triggers when robot is lifted; verified live), `bit 4` (`0x10`) = On charging dock |
| `36` | 1 | `uint8` | **Attachment bitmask:** `bit 2` (`0x04`) = Dustbin installed (`4` = present, `0` = removed; verified live) |
| `37` | 1 | `uint8` | **Live battery voltage × 10** (`byte[37] / 10.0` V, e.g. `154` = `15.4 V`; verified live during charging & discharging) |

All high-power actuators (`0x42` wheel drive, `0x43` vacuum blower, `0x44` side brush, `0x45` main brush) and dock charging/auto-docking have been verified live on battery power.
