# Battery Power Monitoring

The **Battery Power** page (`/battery`) provides live battery telemetry, remaining runtime estimation, CC/CV charging phase detection, and 30-minute rolling history graphs inside the OpenMANET web UI.

![Battery Power page](images/battery-power.png)

## How It Works

* **Conditional Sidebar Tab:** On load, the UI calls `BatteryService.GetBatteryStatus` over ConnectRPC. The **Battery Power** tab only appears in the left sidebar (and mobile overflow menu) when `available: true` is returned, keeping the interface clean on radios without battery hardware.
* **Background Telemetry Sampler:** `internal/battery/monitor.go` polls registered `battery.Provider` implementations every 2 seconds and stores up to 900 samples (~30 minutes) in an in-memory ring buffer, exposed via `openmanet.battery.v1.BatteryService/GetBatteryStatus`.
* **KPI Cards & Graphs:**
  * **Battery Remaining (`%`):** Mapped from a 3S Li-ion open-circuit voltage curve (`9.60 V`–`12.60 V`), with per-cell voltage estimate and remaining `mAh`.
  * **Est. Time Remaining:** Computed from the selected **Pack Capacity** (`2000`–`10000 mAh`, persisted in `localStorage`) and instantaneous load/charge current.
  * **CC/CV Charging Protocol (`cccv_phase`):** Classifies Li-ion charging into `cc` (Constant Current bulk), `cv` (Constant Voltage taper above `12.45 V` with a `1.35x` taper estimate), `full` (charge termination), `discharge`, or `standby`.
  * **History Charts:** Interactive canvas charts for Pack Voltage (`V`), Battery Charge (`%`), Power Draw (`W`), and Current (`mA`) with hover crosshairs.

## Extensible Provider Architecture

Battery telemetry is abstracted behind the `battery.Provider` interface in `internal/battery/monitor.go`:

```go
type Provider interface {
	Name() string
	Read(ctx context.Context) (Reading, error)
}
```

Currently, `ina219I2CProvider` (`internal/battery/i2c_linux.go`) implements the `i2c` protocol for `/dev/i2c-1` at address `0x41`. Additional protocols (e.g., SMBus, `/sys/class/power_supply`, USB HID, or UART BMS) can be added by implementing `battery.Provider` and passing them to `battery.NewMonitor(...)`.

---

## Tested Hardware Setup

This feature was developed and verified on the following hardware stack:

* **Radio / SBC:** Raspberry Pi Zero 2 W running OpenMANET 24.10 (`aarch64`)
* **I2C Adapter:** SparkFun Qwiic SHIM for Raspberry Pi (friction-fit on GPIO Pins 1–10)
* **UPS / Battery Pack:** Waveshare UPS Module 3S (3S 18650 Li-ion, onboard INA219 at I2C address `0x41` with a `0.01 Ω` shunt resistor)

### Wiring (Qwiic SHIM → Waveshare UPS Module 3S)

Using a 4-pin Qwiic-to-Female Jumper cable connected to the 5-pin expansion header (`5V`, `3V3`, `GND`, `SDA`, `SCL`) on the Waveshare UPS Module 3S:

| Qwiic Wire | Signal | Waveshare UPS Pin | Notes |
| :--- | :--- | :--- | :--- |
| **Black** | `GND` | `GND` | Connect |
| **Blue** | `SDA` | `SDA` | Connect |
| **Yellow** | `SCL` | `SCL` | Connect |
| **Red** | `3.3V` | *(Unconnected)* | **Leave disconnected** — both boards regulate 3.3 V independently |

* Power the Raspberry Pi from the UPS Module 3S's USB-C output port (not via the 5-pin header).
* Ensure the I2C logic-level jumper on the Waveshare UPS Module 3S is set to `3.3V`.

### Enabling I2C on Raspberry Pi Zero 2 W

On OpenMANET / OpenWrt images where `/boot/distroconfig.txt` only enables `dtparam=i2c1=on` under `[pi3]` and `[pi4]`, add the following under `[all]` in `/boot/config.txt` and reboot:

```ini
dtparam=i2c_arm=on
```

Verify detection with `i2c-tools`:

```sh
i2cdetect -y 1
```

Address `41` (`0x41`) should appear on `/dev/i2c-1`.
