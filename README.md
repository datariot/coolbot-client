# CoolBot Client

A Go client library for [CoolBot Pro](https://www.storeitcold.com/product/coolbot-pro/) temperature controllers that publishes metrics to MQTT.

## Features

- WebSocket client for CoolBot Pro's Blynk-based protocol
- Real-time temperature and device status updates
- MQTT publishing for integration with Telegraf/InfluxDB
- Support for multiple devices

## Installation

```bash
go install github.com/datariot/coolbot-client/cmd/coolbot-exporter@latest
```

Or build from source:

```bash
git clone https://github.com/datariot/coolbot-client.git
cd coolbot-client
task build
```

## Usage

```bash
# Using flags
coolbot-exporter \
  -email user@example.com \
  -password yourpassword \
  -mqtt-broker tcp://minis.local:1883

# Using environment variables
export COOLBOT_EMAIL=user@example.com
export COOLBOT_PASSWORD=yourpassword
coolbot-exporter
```

### Options

| Flag | Env Var | Default | Description |
|------|---------|---------|-------------|
| `-email` | `COOLBOT_EMAIL` | - | CoolBot account email |
| `-password` | `COOLBOT_PASSWORD` | - | CoolBot account password |
| `-server` | - | `cb.storeitcold.com` | CoolBot server |
| `-mqtt-broker` | `MQTT_BROKER` | `tcp://minis.local:1883` | MQTT broker URL |
| `-mqtt-client-id` | - | `coolbot-exporter` | MQTT client ID |
| `-mqtt-username` | `MQTT_USERNAME` | - | MQTT username (optional) |
| `-mqtt-password` | `MQTT_PASSWORD` | - | MQTT password (optional) |
| `-mqtt-prefix` | - | `farm/sensors/coolbot` | MQTT topic prefix |
| `-interval` | - | `15s` | Publish interval |
| `-log-level` | - | `info` | Log level (debug, info, warn, error) |
| `-profile-refresh` | - | `60s` | How often the controller's online status is re-read from the cloud (`0` disables) |
| `-stale-after` | - | `0` (off) | Treat a controller that has sent nothing for this long as offline |

### When the controller goes away

The exporter's own connection to the cloud says nothing about the controller:
when the cooler loses power, that connection stays up. `online` follows the
controller itself, by three signals, any one of which makes it `0`:

1. **The cloud's notice.** `DEVICE_OFFLINE` marks it offline at once.
2. **The profile.** Every `-profile-refresh` the device's `status` is re-read.
3. **Silence** (off by default). With `-stale-after`, no pin write for that
   long counts as offline, whatever the cloud says.

While a controller is offline only `online=0` is published, at the moment of
the transition and then every interval. The last readings are dropped, not
repeated. A pin write from the controller brings it back (so does the cloud
saying `ONLINE`, unless silence took it offline); after that only values
received since the return are published, plus the cloud's stored settings
(set point, thresholds) from the next profile re-read, as at startup. Every
transition is logged at info with its reason (`cloud notification`,
`profile status`, `staleness`, `hardware message`, `cloud connection lost`)
and the silence that preceded it. Three profile re-reads in a row without an
answer end the session and the exporter reconnects.

To choose a `-stale-after`, run with `-log-level debug` for a few days and
read the hourly `longest silence between hardware messages` lines; set it
well above the longest one a healthy controller produced.

Signals 1 and 2 follow the Blynk legacy server's behaviour and have not been
seen from the vendor cloud yet: see
[docs/PROTOCOL.md](docs/PROTOCOL.md#controller-presence). Prove them by
unplugging the controller and watching the log.

## MQTT Topics

Data is published to `farm/sensors/coolbot/<attribute>` with plain float values:

| Topic | Description | Example |
|-------|-------------|---------|
| `farm/sensors/coolbot/room_temp` | Room temperature (°F) | `41.50` |
| `farm/sensors/coolbot/frost_temp` | Evaporator-fin temperature (°F) | `39.20` |
| `farm/sensors/coolbot/set_point` | Target set point (°F) | `42.00` |
| `farm/sensors/coolbot/heater_on` | Calling for cooling: heater warming the AC's sensor | `1` |
| `farm/sensors/coolbot/power_on` | Power switch in the app | `1` |
| `farm/sensors/coolbot/status` | Controller status word (`OK`, `Hot`, `Cold`, faults) | `OK` |
| `farm/sensors/coolbot/too_hot_temp` | Too-hot alert threshold (°F) | `45.00` |
| `farm/sensors/coolbot/too_cold_temp` | Too-cold alert threshold (°F) | `38.00` |
| `farm/sensors/coolbot/alarm_hot` | Too-hot alarm (> 0 = raised; the controller sends 255) | `255` |
| `farm/sensors/coolbot/alarm_cold` | Too-cold alarm (> 0 = raised) | `0` |
| `farm/sensors/coolbot/room_sensor_error` | Room sensor fault (> 0 = raised) | `0` |
| `farm/sensors/coolbot/fins_sensor_error` | Fins sensor fault (> 0 = raised) | `0` |
| `farm/sensors/coolbot/heater_error` | Heater fault (> 0 = raised) | `0` |
| `farm/sensors/coolbot/rssi` | WiFi signal strength (dBm) | `-71` |
| `farm/sensors/coolbot/online` | Controller reachable (see "When the controller goes away") | `1` |

Real-time pin changes also publish under the names in
[docs/PROTOCOL.md](docs/PROTOCOL.md#virtual-pin-mapping); a pin the vendor
table does not name goes out as `pin_<n>`. There is no compressor or humidity
topic: the CoolBot has neither reading.

## MCP server (`coolbot-mcp`)

A second binary that lets an agent read the controller and, unless it is
read-only, change its settings. It keeps its own single session with the
vendor cloud, with the same reconnect and offline handling as the exporter.

> **No write has been tried against the real controller.** The write path
> follows the Blynk legacy app protocol (see
> [docs/PROTOCOL.md](docs/PROTOCOL.md#writing-a-pin)); the tests run against a
> fake cloud. Do the supervised checks below before trusting it, and start
> with `COOLBOT_MCP_READONLY=true` if in doubt.

```bash
# stdio (the default), for a local MCP client
COOLBOT_EMAIL=... COOLBOT_PASSWORD=... coolbot-mcp

# streamable HTTP, as the blossom server does it
MCP_HTTP_MODE=true MCP_HTTP_ADDR=:8096 COOLBOT_EMAIL=... COOLBOT_PASSWORD=... coolbot-mcp

# register with Claude Code
claude mcp add coolbot -e COOLBOT_EMAIL=... -e COOLBOT_PASSWORD=... -- /path/to/coolbot-mcp
claude mcp add --transport http coolbot http://minis:8096/
```

The HTTP endpoint has **no login**. Anyone who can reach the port can change
the cooler's set point. Publish it on loopback or the tailnet only, never on
all interfaces, and never through a public tunnel.

### Tools

| Tool | Arguments | What it does |
|------|-----------|--------------|
| `coolbot_status` | `device_id?`, `format?` (`markdown`/`json`) | Online or offline and why, status word, the five alarm/fault flags, Wi-Fi, firmware, and every pin with its value, source and age |
| `coolbot_describe` | `format?` | The pin table: every pin, what it means, which can be written and within what limits |
| `coolbot_set` | `action`, `value?`, `reason`, `confirm?`, `device_id?` | `set_point`, `too_hot_temp`, `too_cold_temp` (value in °F), `power_on`, `alerts_on`, `sms_alerts_on`, `email_alerts_on`, `set_point_alerts_on` |
| `coolbot_disable` | `action`, `reason`, `confirm_action?`, `device_id?` | `power_off`, `alerts_off`, `sms_alerts_off`, `email_alerts_off`, `set_point_alerts_off`. Only with `COOLBOT_MCP_ALLOW_DISABLE=true` |

A value is shown only if it arrived in this session, and since the controller
was last online; otherwise it reads `not received`. Source `controller` means
the controller sent it; `cloud stored` is the cloud's saved copy of a setting.

### Guard rails on writes

- **Preview first.** Without `confirm: true` a call shows the device, the
  setting, the current and new value and the consequence, and writes nothing.
  `coolbot_disable` wants `confirm_action` set to the action's own name.
- **Read-back.** After a write the server waits for the controller to send the
  new value back. Only then is the result `CONFIRMED`. No read-back in time,
  or a read-back of another value, is `NOT CONFIRMED` and is reported as a
  failure; so is a refusal from the cloud.
- **Refused** when the controller is offline, when the setting's current value
  has not been received, when a value is not a plain number to 0.1 °F, and
  outside the limits below.
  The current value may be the cloud's stored copy when the controller has
  not sent the setting itself; the preview says which it is.
- **A reason is required** and every call to a write tool (preview, refusal,
  write) leaves one JSON line in the log, and in `COOLBOT_MCP_AUDIT_FILE` when
  set: time, action, setting, old and new value, reason, outcome, whether it
  was sent and confirmed. If that file cannot be written, nothing is written
  to the controller either.
- `fins_set_temp` and `heater_delay` cannot be written: their scale is unknown.

| Variable | Default | Meaning |
|----------|---------|---------|
| `COOLBOT_MCP_READONLY` | `false` | `true`: no write tool exists; `tools/list` shows only the two read tools |
| `COOLBOT_MCP_ALLOW_DISABLE` | `false` | `true`: offer `coolbot_disable` (power off, alerts off) |
| `COOLBOT_MCP_SET_POINT_MIN` / `_MAX` | `33` / `50` | Allowed set point, °F |
| `COOLBOT_MCP_SET_POINT_MAX_STEP` | `5` | Largest set point change in one write, °F |
| `COOLBOT_MCP_ALARM_GAP_MIN` | `1` | Too-hot must be this far above the set point, too-cold this far below, °F |
| `COOLBOT_MCP_TOO_HOT_MAX` | `55` | Highest too-hot threshold, °F |
| `COOLBOT_MCP_TOO_COLD_MIN` | `30` | Lowest too-cold threshold, °F |
| `COOLBOT_MCP_CONFIRM_TIMEOUT` | `45s` | How long to wait for the read-back |
| `COOLBOT_MCP_AUDIT_FILE` | - | Append-only audit file |
| `COOLBOT_MCP_PROFILE_REFRESH` | `60s` | As the exporter's `-profile-refresh` |
| `COOLBOT_MCP_STALE_AFTER` | `0` | As the exporter's `-stale-after` |
| `COOLBOT_MCP_LOG_LEVEL` | `info` | Logs go to stderr |
| `COOLBOT_SERVER` | `cbws.storeitcold.com` | Vendor server |

A value that does not parse stops the server from starting.

### One login or two

Whether the vendor cloud lets the exporter and the MCP server be logged in at
the same time with one account is **not known**. docs/PROTOCOL.md records
nothing about it; the Blynk legacy server allows several app sessions per
account, so it probably works. Watch both logs after starting the second one:
if either keeps reconnecting, run only `coolbot-mcp` and let it publish too:

```bash
COOLBOT_MCP_PUBLISH_MQTT=true MQTT_BROKER=tcp://minis.local:1883 coolbot-mcp
```

That publishes exactly what the exporter does (`MQTT_USERNAME`,
`MQTT_PASSWORD`, `MQTT_PREFIX`, `MQTT_CLIENT_ID` default `coolbot-mcp`,
`COOLBOT_MCP_PUBLISH_INTERVAL` default `15s`). Stop the exporter first: two
publishers on the same topics would interleave.

### First checks on the real controller

Do these with someone at the cooler, in this order:

1. `coolbot_status`: compare every value with the vendor app.
2. `coolbot_set` `set_point` to its **current** value with `confirm: true`. It
   changes nothing. `CONFIRMED` proves the whole path; `NOT CONFIRMED` means
   the controller does not write a setting back, and the read-back rule needs
   rethinking before any real write.
3. Move `too_hot_temp` by 1 °F and back, checking the vendor app each time.

## Telegraf Configuration

Add to your `telegraf.conf` to consume these topics:

```toml
[[inputs.mqtt_consumer]]
  servers = ["tcp://localhost:1883"]
  topics = ["farm/sensors/coolbot/#"]
  data_format = "value"
  data_type = "float"

  [[inputs.mqtt_consumer.topic_parsing]]
    topic = "farm/sensors/+/+"
    measurement = "measurement/_/_"
    tags = "_/device/field"
```

## Library Usage

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/datariot/coolbot-client/internal/client"
)

func main() {
    cb := client.New("user@example.com", "password")

    if err := cb.Connect(context.Background()); err != nil {
        log.Fatal(err)
    }
    defer cb.Close()

    // Register for updates
    cb.OnUpdate(func(update client.DeviceUpdate) {
        fmt.Printf("%s = %s\n", update.PinName, update.Value)
    })

    // Get current device state
    devices := cb.GetDevices()
    for _, dev := range devices {
        fmt.Printf("Device %s: %.1f°F\n", dev.Name, dev.RoomTemp)
    }

    // Listen for real-time updates
    cb.Listen(context.Background())
}
```

## Testing with mosquitto

```bash
# Subscribe to all coolbot topics
mosquitto_sub -h minis.local -t "farm/sensors/coolbot/#" -v

# You should see:
# farm/sensors/coolbot/room_temp 41.50
# farm/sensors/coolbot/frost_temp 39.20
# farm/sensors/coolbot/set_point 42.00
# ...
```

## Protocol Documentation

See [docs/PROTOCOL.md](docs/PROTOCOL.md) for details on the Blynk-based WebSocket protocol.

## License

MIT
