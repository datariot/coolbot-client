# CoolBot Client

MQTT exporter for CoolBot Pro temperature controllers. Connects via WebSocket (Blynk protocol), publishes real-time metrics to MQTT for Telegraf/InfluxDB ingestion.

## Structure
```
cmd/coolbot-exporter/main.go    # Exporter: cloud -> MQTT
cmd/coolbot-mcp/                # MCP server: coolbot_status, coolbot_describe, coolbot_set, coolbot_disable
internal/
  client/client.go              # WebSocket connection, device state
  client/write.go               # WritePin with read-back; Run (connect/listen/reconnect loop)
  client/presence.go            # Is the controller itself online: cloud notices, profile re-read, silence
  cloudtest/                    # Fake cloud (WebSocket server) for tests
  metrics/mqtt.go               # MQTT publisher
  metrics/exporter.go           # What gets published, and when (shared by both binaries)
  protocol/                     # Blynk auth, message parsing, pin defs
docs/PROTOCOL.md                # Protocol reverse engineering notes
```

## Commands
```
task build          # → bin/coolbot-exporter, bin/coolbot-mcp
task run            # build + run
task dev            # run with debug logging
task test           # run tests
task docker         # build container image
```

## Config
Credentials via flags or env vars: `COOLBOT_EMAIL`, `COOLBOT_PASSWORD`
`-profile-refresh` (60s) re-reads the controller's online status; `-stale-after` (off) treats silence as offline.
When a controller is offline only `online=0` is published. Never add a topic: the downstream mapper drops unknown ones.
MQTT broker defaults to `tcp://minis.local:1883`, configurable topic prefix and publish interval.

## Dependencies
- `github.com/coder/websocket` — WebSocket client
- `github.com/eclipse/paho.mqtt.golang` — MQTT publisher

## MCP server rules
The controller runs a cooler holding a crop; a wrong write is expensive.
- Mirror the blossom MCP server's conventions: tools named `coolbot_*`, an `action` enum, handlers return error results (`errorResult`), stdio by default, `MCP_HTTP_MODE=true` for streamable HTTP.
- A write is previewed unless confirmed, needs a `reason`, is audited, and is reported as done only when the controller sends the new value back. Never report an unconfirmed write as success, and never update local state from a write.
- Never show a value that was not received this session: say "not received".
- Anything that turns protection off (power, alerts) belongs in `coolbot_disable`, behind `COOLBOT_MCP_ALLOW_DISABLE`. `COOLBOT_MCP_READONLY=true` must leave no write tool registered.
- Credentials come from the environment only; no password, hash or device token in logs, tool results or the audit file.
- The write path and the offline notices are inferred from the Blynk legacy protocol, not captured from the vendor cloud. docs/PROTOCOL.md says which is which; keep it honest when something is confirmed on the real controller.
