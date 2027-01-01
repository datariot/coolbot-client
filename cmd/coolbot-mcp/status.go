package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/datariot/coolbot-client/internal/client"
	"github.com/datariot/coolbot-client/internal/protocol"
)

const notReceived = "not received"

// Where a value shown in the status came from.
const (
	sourceController = "controller"   // the controller sent it this session
	sourceStored     = "cloud_stored" // the cloud's stored value from the profile; not a live reading
	sourceNone       = "not_received"
)

// pinView is one pin as the status reports it. Value is nil when nothing
// has been received since the controller was last seen online: a value
// from an earlier session, or from before an outage, is never shown.
type pinView struct {
	Pin        int      `json:"pin"`
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Unit       string   `json:"unit,omitempty"`
	Value      *string  `json:"value"`
	Source     string   `json:"source"`
	ReceivedAt string   `json:"received_at,omitempty"`
	AgeSeconds *float64 `json:"age_seconds,omitempty"`
	Writable   bool     `json:"writable"`
}

type hardwareView struct {
	BoardType          string `json:"board_type,omitempty"`
	ConnectionType     string `json:"connection_type,omitempty"`
	ProfileFirmware    string `json:"profile_firmware,omitempty"`
	ProfileBuild       string `json:"profile_build,omitempty"`
	HeartbeatIntervalS int    `json:"heartbeat_interval_s,omitempty"`
	FirmwareVersion    string `json:"firmware_version"`
	HardwareRevision   string `json:"hardware_revision"`
}

type deviceView struct {
	DeviceID            int               `json:"device_id"`
	Name                string            `json:"name"`
	SessionConnected    bool              `json:"session_connected"`
	Online              bool              `json:"online"`
	CloudStatus         string            `json:"cloud_status"`
	OfflineReason       string            `json:"offline_reason,omitempty"`
	LastHardwareAgeS    *float64          `json:"last_hardware_age_seconds,omitempty"`
	CloudConnectTime    string            `json:"cloud_connect_time,omitempty"`
	CloudDisconnectTime string            `json:"cloud_disconnect_time,omitempty"`
	StatusWord          string            `json:"status_word"`
	Alarms              map[string]string `json:"alarms"`
	RSSI                string            `json:"rssi_dbm"`
	Hardware            hardwareView      `json:"hardware"`
	Pins                []pinView         `json:"pins"`
}

// alarmPins are the five flags, in the order they are reported.
var alarmPins = []struct {
	pin   int
	label string
}{
	{protocol.PinAlarmHot, "too hot"},
	{protocol.PinAlarmCold, "too cold"},
	{protocol.PinRoomSensorError, "room sensor fault"},
	{protocol.PinFinsSensorError, "fins sensor fault"},
	{protocol.PinHeaterError, "heater fault"},
}

// flagWord turns an alarm pin's raw value into plain words. The controller
// writes 255 for raised; anything above zero counts, as in the vendor's
// alert rules.
func flagWord(raw string, ok bool) string {
	if !ok {
		return notReceived
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return fmt.Sprintf("unreadable (%q)", raw)
	}
	if v > 0 {
		return "RAISED"
	}
	return "clear"
}

func epochMillis(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// buildDeviceView assembles the status of one device at time now.
func (a *app) buildDeviceView(dev client.DeviceState, now time.Time) deviceView {
	view := deviceView{
		DeviceID:         dev.ID,
		Name:             dev.Name,
		SessionConnected: a.cb.Connected(),
		Online:           dev.Online(),
		CloudStatus:      dev.CloudStatus,
		OfflineReason:    dev.OfflineReason,
		Alarms:           map[string]string{},
	}
	if view.CloudStatus == "" {
		view.CloudStatus = "unknown (no session with the cloud)"
	}
	if dev.Stale {
		view.OfflineReason = client.ReasonStaleness
	}
	if !dev.LastHardware.IsZero() && dev.Online() {
		age := now.Sub(dev.LastHardware).Seconds()
		view.LastHardwareAgeS = &age
	}
	if info, ok := a.cb.DeviceInfo(dev.ID); ok {
		view.CloudConnectTime = epochMillis(info.ConnectTime)
		view.CloudDisconnectTime = epochMillis(info.DisconnectTime)
		view.Hardware = hardwareView{
			BoardType:          info.BoardType,
			ConnectionType:     info.ConnectionType,
			ProfileFirmware:    info.HardwareInfo.Version,
			ProfileBuild:       info.HardwareInfo.Build,
			HeartbeatIntervalS: info.HardwareInfo.HeartbeatInterval,
		}
	}

	value := func(pin int) string {
		if v, ok := dev.Pins[pin]; ok {
			return v
		}
		return notReceived
	}
	view.StatusWord = value(protocol.PinStatus)
	view.RSSI = value(protocol.PinRSSI)
	view.Hardware.FirmwareVersion = value(protocol.PinFirmwareVersion)
	view.Hardware.HardwareRevision = value(protocol.PinHardwareRevision)
	for _, alarm := range alarmPins {
		raw, ok := dev.Pins[alarm.pin]
		view.Alarms[protocol.PinName(alarm.pin)] = flagWord(raw, ok)
	}

	// Every pin in the table, then any other pin the controller sent.
	pins := map[int]bool{}
	for _, info := range protocol.PinTable {
		pins[info.Pin] = true
	}
	for pin := range dev.Pins {
		pins[pin] = true
	}
	order := make([]int, 0, len(pins))
	for pin := range pins {
		order = append(order, pin)
	}
	sort.Ints(order)
	for _, pin := range order {
		info := protocol.LookupPin(pin)
		pv := pinView{Pin: pin, Name: info.Name, Kind: string(info.Kind), Unit: info.Unit, Source: sourceNone, Writable: a.writable(pin)}
		if raw, ok := dev.Pins[pin]; ok {
			v := raw
			pv.Value = &v
			seen := dev.PinSeen[pin]
			pv.Source = sourceStored
			if seen.FromController {
				pv.Source = sourceController
			}
			if !seen.At.IsZero() {
				pv.ReceivedAt = seen.At.UTC().Format(time.RFC3339)
				age := now.Sub(seen.At).Seconds()
				pv.AgeSeconds = &age
			}
		}
		view.Pins = append(view.Pins, pv)
	}
	return view
}

func ageWords(seconds float64) string {
	d := time.Duration(seconds * float64(time.Second))
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds ago", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh %02dm ago", int(d.Hours()), int(d.Minutes())%60)
	}
}

func renderDeviceView(v deviceView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s (device %d)\n\n", v.Name, v.DeviceID)
	switch {
	case !v.SessionConnected:
		b.WriteString("**NOT CONNECTED to the CoolBot cloud.** Nothing below is current; the server is reconnecting.\n\n")
	case v.Online:
		b.WriteString("**Controller ONLINE.**")
		if v.LastHardwareAgeS != nil {
			fmt.Fprintf(&b, " Last message from it %s.", ageWords(*v.LastHardwareAgeS))
		}
		b.WriteString("\n\n")
	default:
		fmt.Fprintf(&b, "**Controller OFFLINE** (%s). It has no power or no Wi-Fi, or the cloud cannot reach it. "+
			"No readings are shown: the last ones before it went away are not readings.\n\n", orDash(v.OfflineReason))
	}
	fmt.Fprintf(&b, "- Cloud status: %s\n", v.CloudStatus)
	if v.CloudConnectTime != "" {
		fmt.Fprintf(&b, "- Cloud's last connect time for the controller: %s\n", v.CloudConnectTime)
	}
	if v.CloudDisconnectTime != "" {
		fmt.Fprintf(&b, "- Cloud's last disconnect time for the controller: %s\n", v.CloudDisconnectTime)
	}
	fmt.Fprintf(&b, "- Status word: %s\n", v.StatusWord)
	fmt.Fprintf(&b, "- Wi-Fi signal: %s", v.RSSI)
	if v.RSSI != notReceived {
		b.WriteString(" dBm")
	}
	b.WriteString("\n\n### Alarms and faults\n\n")
	for _, alarm := range alarmPins {
		fmt.Fprintf(&b, "- %s: %s\n", alarm.label, v.Alarms[protocol.PinName(alarm.pin)])
	}
	b.WriteString("\n### Hardware\n\n")
	fmt.Fprintf(&b, "- Firmware version (controller): %s\n", v.Hardware.FirmwareVersion)
	fmt.Fprintf(&b, "- Hardware revision (controller): %s\n", v.Hardware.HardwareRevision)
	if v.Hardware.BoardType != "" || v.Hardware.ProfileFirmware != "" {
		fmt.Fprintf(&b, "- Cloud profile: board %s, connection %s, library %s, build %s, heartbeat %ds\n",
			orDash(v.Hardware.BoardType), orDash(v.Hardware.ConnectionType), orDash(v.Hardware.ProfileFirmware),
			orDash(v.Hardware.ProfileBuild), v.Hardware.HeartbeatIntervalS)
	}
	b.WriteString("\n### Pins\n\n")
	b.WriteString("Source `controller` = sent by the controller this session. `cloud stored` = the cloud's saved value of a setting, not a live reading.\n\n")
	b.WriteString("| Pin | Name | Value | Source | Received | Writable |\n|---|---|---|---|---|---|\n")
	for _, p := range v.Pins {
		val, src, when := notReceived, "—", "—"
		if p.Value != nil {
			val = *p.Value
			if p.Unit != "" {
				val += " " + p.Unit
			}
			src = "controller"
			if p.Source == sourceStored {
				src = "cloud stored"
			}
			if p.AgeSeconds != nil {
				when = ageWords(*p.AgeSeconds)
			}
		}
		writable := ""
		if p.Writable {
			writable = "yes"
		}
		fmt.Fprintf(&b, "| v%d | %s | %s | %s | %s | %s |\n", p.Pin, p.Name, val, src, when, writable)
	}
	return b.String()
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}
