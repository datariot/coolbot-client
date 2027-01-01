# CoolBot Pro - Blynk Protocol Specification

## Overview

CoolBot Pro uses a customized Blynk IoT platform for device communication. This document describes the WebSocket protocol for building third-party clients.

## Connection Details

| Property | Value |
|----------|-------|
| Protocol | Blynk WebSocket (Secure) |
| Transport | WebSocket over HTTPS |
| Server | `cb.storeitcold.com` |
| App Version | 1.22.2 |
| Build Number | 12220000 |

## Message Format

```
COMMAND_NAME @message_id: [param1·param2·param3·...]
```

- **Separator**: Middle dot `·` (U+00B7) - NOT underscore or dash
- **Message ID**: Incremental counter per session (starts at 1)
- **Encoding**: UTF-8 (GZIP for profile data)

## Authentication Flow

### 1. LOGIN Request

```
LOGIN @1: [email·password_hash·clientType·buildNumber·platform]
```

**Parameters:**
- `email`: User email address
- `password_hash`: Base64-encoded password hash
- `clientType`: "Other" (or device-specific identifier)
- `buildNumber`: Version identifier (12220000)
- `platform`: "Blynk" (or device platform)

**Example:**
```
LOGIN @1: [user@example.com·I8bWMbPeFIpL6+Zp5NsOJVYOALwGN9GgktVuAFhXcJE=·Other·12220000·Blynk]
```

### 2. LOGIN Response

```
RESPONSE @1 = Ok
```

## Core Commands

### LOAD_PROFILE_GZIPPED

Fetches the complete user profile including all devices and current values.

```
LOAD_PROFILE_GZIPPED @2: []
```

**Response**: GZIP-compressed JSON containing:
- Dashboard configurations
- Device list with tokens and status
- Widget definitions and pin mappings
- All virtual pin current values

### GET_PROJECT_BY_TOKEN

Gets device project details by token.

```
GET_PROJECT_BY_TOKEN @3: [device_token]
```

**Parameters:**
- `device_token`: 32-character hex device token

### HARDWARE (Real-time Updates)

Streaming updates use a special message ID `@7778`:

```
HARDWARE @7778: [dashboardId·vw·pin·value]
```

**Parameters:**
- `dashboardId`: Project dashboard ID
- `vw`: Data type (virtual write)
- `pin`: Virtual pin number (0-255)
- `value`: Current value

## Virtual Pin Mapping

From the vendor web app's own pin table (cb.storeitcold.com `main.js`, the
CoolBot device class's `pinAssignments`) and the app's widget labels. An
earlier version of this table guessed; v9 and v10 were wrong (KB-1163). The
CoolBot has **no compressor or humidity reading**: it runs the AC by warming
the AC's temperature sensor, so v26 `heaterOn` is its call for cooling.

| Pin | Vendor name | Meaning | Example |
|-----|-------------|---------|---------|
| v0 | roomTemp | Room temperature (°F) | `55.652` |
| v1 | finsTemp | Evaporator-fin temperature (°F) | `56.390` |
| v2 | status | Status word: `OK`, `Hot`, `Cold`, `Room`/`Fins`/`Heater`/`Hardware` faults | `Hot` |
| v4 | setTemp | Set point (°F) | `41.998` |
| v6 | finsSetTemp | Fin-temperature setting (integer) | `1` |
| v8 | heaterDelay | Heater delay (integer) | `1` |
| v9 | powerOn | Power switch in the app (0/1) | `1` |
| v10 | notifyOn | Alerts enabled (0/1) | `1` |
| v12 | tooHotTemp | Too-hot alert threshold (°F) | `45` |
| v13 | (alert rule) | Too-hot alarm raised (> 0) | `255` |
| v16 | tooColdTemp | Too-cold alert threshold (°F) | `38` |
| v17 | (alert rule) | Too-cold alarm raised (> 0) | `0` |
| v18 | (RSSI widget) | Wi-Fi signal (dBm) | `-70` |
| v20 | firmwareVersion | Firmware version | `7.9.6` |
| v22 | notifyEmailOn | Email alerts (0/1) | `0` |
| v23 | notifySmsOn | SMS alerts (0/1) | `1` |
| v25 | macAddress | MAC address | |
| v26 | heaterOn | Heater warming the AC sensor = calling for cooling (0/1) | `1` |
| v30 | (alert rule) | Room sensor fault (> 0) | `0` |
| v31 | (alert rule) | Fins sensor fault (> 0) | `0` |
| v32 | (alert rule) | Heater fault (> 0) | `0` |
| v36 | hardwareVersion | Hardware revision | `7.A` |
| v37 | notifyOnSetPointChange | Alert on set-point change (0/1) | |
| v100 | offlineFlag | Offline flag (0/1) | `0` |

"(alert rule)" pins are not in `pinAssignments`; their meaning is the
account's own SMS alert rules (the eventor widget), each "pin > 0". Other pins
the controller writes (v7 `30 sec`, v14, v19, v21, v24, v33, v35) have no name
in either; the exporter publishes them as `pin_<n>`.

## Device Information Structure

```json
{
  "id": 0,
  "name": "CoolBot",
  "boardType": "ESP8266",
  "token": "<device token>",
  "connectionType": "WI_FI",
  "status": "ONLINE",
  "disconnectTime": 1769824786398,
  "connectTime": 1769828523150,
  "lastLoggedIP": "67.165.209.53",
  "hardwareInfo": {
    "version": "0.4.8",
    "boardType": "Arduino",
    "build": "Oct 28 2024 17:45:49",
    "heartbeatInterval": 10
  }
}
```

## Controller Presence

**Status: not yet observed on the vendor cloud.** Nothing in this section
comes from captured traffic, except that the profile's device object has
`status` and `disconnectTime` (above). The rest is how the open-source Blynk
legacy server behaves, which this cloud is a customised copy of. The client
handles all of it and logs what actually arrives; confirm by unplugging the
controller with the exporter at `-log-level debug`.

| Signal | Wire form | Source |
|--------|-----------|--------|
| Device dropped | command 71 `DEVICE_OFFLINE`, message id 0, body `dashId-deviceId` | Blynk legacy (assumed) |
| Device logged in | command 4 `HARDWARE_CONNECTED`, body `dashId-deviceId` | Blynk legacy (assumed) |
| Device dropped, old servers | `RESPONSE` with status 18, message id 0, no device named | Blynk legacy (assumed) |
| Cloud's record | profile device `status` `ONLINE`/`OFFLINE`, `disconnectTime` (ms) | `status` field captured; that it turns `OFFLINE` during a session is assumed |

Notes from the Blynk legacy server source, all to be checked here:

- The server notices a controller that lost power only by its heartbeat: it
  drops a device idle for about 2.3 x `heartbeatInterval` (10 s here, so about
  23 s). Until then nothing says offline.
- It may send **no** `DEVICE_OFFLINE` to app clients: when the project has a
  notification widget set to notify on offline, it sends a push notification
  instead. So the notice cannot be the only signal; the profile re-read is
  what the exporter relies on.
- `LOAD_PROFILE_GZIPPED` may be sent again on a live connection; the answer
  has the request's message id and command 24. Other messages can arrive
  before it.
- `HARDWARE` on an app connection is a write made by the controller. A write
  made by another app session arrives as command 25 (`APP_SYNC`), so a
  `HARDWARE` message is taken as proof the controller is alive.
- The first `HARDWARE` parameter may be `dashId-deviceId` rather than the
  bare `dashId` shown above; the client accepts both.

Pin v100 `offlineFlag` is in the vendor's pin table. Who writes it, and when,
is unknown; the exporter does not use it.

## Writing a Pin

**Status: inferred, never captured and never tried.** Everything recorded
from the vendor cloud so far is traffic it sends. This is how an app client
of a Blynk legacy server changes a setting, and what `coolbot-mcp` does:

```
HARDWARE @<next id>: [dashId-deviceId·vw·pin·value]
```

- The body is the same four fields as the updates the cloud sends. Legacy
  servers accept the first as `dashId-deviceId` or as a bare `dashId` (device
  0). The client copies whichever form the cloud used in the last `HARDWARE`
  it received, and uses `dashId-deviceId` before it has seen one.
- The server stores the value in the project's pin storage and forwards it to
  the device. **It answers nothing on success.** It answers
  `RESPONSE @<same id>` only to refuse: 7 device not in network (offline),
  2 or 11 illegal command, 6 not allowed, 1 quota.
- Nothing in the protocol makes the device acknowledge. Whether the CoolBot
  firmware writes a changed setting back (as a `HARDWARE` update the cloud
  forwards) is unknown. `coolbot-mcp` requires that read-back to call a write
  confirmed, within 0.05 °F for temperatures: the controller has been seen
  holding 41.998 for a set point of 42.
- Writes from another app session reach this one as command 25 (`APP_SYNC`),
  not `HARDWARE`. The client does not act on them; a setting changed in the
  vendor app is picked up from the pin storage at the next profile re-read.

Which pins are settings is read off the vendor's `pinAssignments` names
(`setTemp`, `tooHotTemp`, `tooColdTemp`, `powerOn`, `notifyOn`,
`notifyEmailOn`, `notifySmsOn`, `notifyOnSetPointChange`, `finsSetTemp`,
`heaterDelay`); none has been seen being written.

## Connection Lifecycle

1. Establish WebSocket connection to `wss://cb.storeitcold.com/...`
2. Send `LOGIN` with credentials → wait for `RESPONSE`
3. Send `LOAD_PROFILE_GZIPPED` → receive profile data
4. Send `GET_PROJECT_BY_TOKEN` for each device (optional)
5. Listen for `HARDWARE` messages continuously (real-time updates)
6. Maintain heartbeat (10 second intervals)

## Implementation Notes

- Password appears to be pre-hashed before transmission (likely SHA256)
- Uses GZIP compression for large profile responses
- Message ordering is important (LOGIN before LOAD_PROFILE)
- Real-time updates use message ID @7778 (streaming format)
- Updates arrive at 10-15 second intervals per device
- Device tokens are 32-character hex strings
