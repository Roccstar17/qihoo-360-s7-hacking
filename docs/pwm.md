# PWM Channels

From `/proc/device-tree/pwm*` and `/sys/kernel/debug/pwm`:

| Chip | MMIO | DT Status | Kernel Consumer / Function |
| --- | --- | --- | --- |
| `pwmchip0` | `0xff180000` | `okay` | **`vdd-core` CPU voltage regulator** (claimed in-kernel; **do not touch**) |
| `pwmchip1` | `0xff180010` | `okay` | Free (`sysfs`), inverse polarity |
| `pwm@ff180020` | `0xff180020` | `disabled` | Unused |
| `pwm@ff180030` | `0xff180030` | `disabled` | Unused |

> **Warning:** `pwmchip0` (`ff180000.pwm`) drives the `vdd-core` PWM regulator (`period: 5003 ns`). It is locked by the kernel (`EBUSY` on export) and must not be modified.

## Findings

- Neither the Lidar motor (controlled via **`GPIO 14`**) nor the vacuum blower (controlled by the MCU via command **`0x43`**) uses `pwmchip0` or `pwmchip1`.
- Top-panel status LEDs on the 360 S7 are controlled via the MCU (`0x46` `setLedMode(type, mode, color)`, where `robControl` uses `type=1`).
