package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/datariot/coolbot-client/internal/client"
	"github.com/datariot/coolbot-client/internal/cloudtest"
	"github.com/datariot/coolbot-client/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	testEmail    = "owner@example.com"
	testPassword = "not-a-real-password-7731"
	testToken    = "0123456789abcdef0123456789abcdef" // the fake cloud's device token
)

type rig struct {
	t     *testing.T
	cloud *cloudtest.Cloud
	cb    *client.Client
	app   *app
	audit string // audit file path
}

// startRig connects an app to a fake cloud. The cloud's pin storage holds a
// set point of 41.998, too-hot 45, too-cold 38 and the switches on; tweak
// changes the configuration before the app is built.
func startRig(t *testing.T, tweak func(*Config)) *rig {
	t.Helper()
	cloud := cloudtest.New(t)
	cloud.SetStored(protocol.PinTooColdTemp, "38")
	cloud.SetStored(protocol.PinPowerOn, "1")
	cloud.SetStored(protocol.PinNotifyOn, "1")

	cfg := DefaultConfig()
	cfg.ConfirmTimeout = 2 * time.Second
	cfg.ProfileRefresh = time.Hour // on, so an unconfirmed write can re-read the stored value
	cfg.AuditFile = filepath.Join(t.TempDir(), "audit.log")
	if tweak != nil {
		tweak(&cfg)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cb := client.New(testEmail, testPassword,
		client.WithURL(cloud.URL()), client.WithLogger(logger), client.WithProfileRefresh(cfg.ProfileRefresh))
	ctx, cancel := context.WithCancel(context.Background())
	if err := cb.Connect(ctx); err != nil {
		cancel()
		t.Fatalf("connect: %v", err)
	}
	go cb.Listen(ctx)
	t.Cleanup(func() {
		cancel()
		cb.Close()
	})
	return &rig{t: t, cloud: cloud, cb: cb, app: newApp(cb, cfg, logger), audit: cfg.AuditFile}
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func (r *rig) set(args map[string]interface{}) *mcp.CallToolResult {
	return r.app.handleWrite(context.Background(), toolSet, setActions, args)
}

func (r *rig) disable(args map[string]interface{}) *mcp.CallToolResult {
	return r.app.handleWrite(context.Background(), toolDisable, disableActions, args)
}

func (r *rig) status(args map[string]interface{}) string {
	r.t.Helper()
	res := r.app.handleStatus(context.Background(), args)
	if res.IsError {
		r.t.Fatalf("status error: %s", text(res))
	}
	return text(res)
}

func (r *rig) waitPin(pin int, value string) {
	r.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if dev, ok := r.cb.GetDevice(cloudtest.DeviceID); ok && dev.Pins[pin] == value {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatalf("timed out waiting for pin %d = %s", pin, value)
}

func (r *rig) waitOffline() {
	r.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if dev, ok := r.cb.GetDevice(cloudtest.DeviceID); ok && !dev.Online() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatal("timed out waiting for the controller to go offline")
}

// auditEntries reads the audit file back.
func (r *rig) auditEntries() []AuditEntry {
	r.t.Helper()
	f, err := os.Open(r.audit)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	var entries []AuditEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e AuditEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			r.t.Fatalf("audit line %q: %v", sc.Text(), err)
		}
		entries = append(entries, e)
	}
	return entries
}

func (r *rig) lastAudit() AuditEntry {
	r.t.Helper()
	entries := r.auditEntries()
	if len(entries) == 0 {
		r.t.Fatal("no audit entry")
	}
	return entries[len(entries)-1]
}

func mustContain(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func mustNotContain(t *testing.T, got string, bans ...string) {
	t.Helper()
	for _, ban := range bans {
		if strings.Contains(got, ban) {
			t.Errorf("found %q in:\n%s", ban, got)
		}
	}
}

// --- status ---

func TestStatusShowsOnlyWhatWasReceived(t *testing.T) {
	r := startRig(t, nil)
	out := r.status(nil)
	mustContain(t, out,
		"Controller ONLINE",
		"| v0 | room_temp | not received | — | — |  |",
		"| v4 | set_point | 41.998 °F | cloud stored |",
		"- Status word: not received",
		"- too hot: not received",
		"- Wi-Fi signal: not received",
		"board ESP8266, connection WI_FI",
		"disconnect time for the controller: 2026-01-31T",
	)
	// The unnamed pins are listed too.
	mustContain(t, out, "| v7 | pin_7 |", "| v100 | offline_flag |")
	mustNotContain(t, out, testToken, testPassword)

	r.cloud.SendHardware(protocol.PinRoomTemp, "41.5")
	r.cloud.SendHardware(protocol.PinStatus, "Hot")
	r.cloud.SendHardware(protocol.PinAlarmHot, "255")
	r.cloud.SendHardware(protocol.PinAlarmCold, "0")
	r.cloud.SendHardware(protocol.PinRSSI, "-71")
	r.cloud.SendHardware(44, "x") // a pin nobody has named
	r.waitPin(44, "x")
	out = r.status(map[string]interface{}{"device_id": float64(cloudtest.DeviceID)})
	mustContain(t, out,
		"| v0 | room_temp | 41.5 °F | controller | 0s ago |",
		"- Status word: Hot",
		"- too hot: RAISED",
		"- too cold: clear",
		"- heater fault: not received",
		"- Wi-Fi signal: -71 dBm",
		"| v44 | pin_44 | x | controller |",
		"| v4 | set_point | 41.998 °F | cloud stored |",
	)
}

func TestStatusJSON(t *testing.T) {
	r := startRig(t, nil)
	r.cloud.SendHardware(protocol.PinRoomTemp, "41.5")
	r.waitPin(protocol.PinRoomTemp, "41.5")
	out := r.status(map[string]interface{}{"format": "json"})
	mustNotContain(t, out, testToken, testPassword)
	var doc struct {
		Devices []deviceView `json:"devices"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if len(doc.Devices) != 1 || !doc.Devices[0].Online {
		t.Fatalf("devices = %+v", doc.Devices)
	}
	byName := map[string]pinView{}
	for _, p := range doc.Devices[0].Pins {
		byName[p.Name] = p
	}
	if p := byName["room_temp"]; p.Value == nil || *p.Value != "41.5" || p.Source != sourceController || p.AgeSeconds == nil {
		t.Errorf("room_temp = %+v", p)
	}
	if p := byName["frost_temp"]; p.Value != nil || p.Source != sourceNone {
		t.Errorf("frost_temp = %+v", p)
	}
	if p := byName["set_point"]; p.Value == nil || p.Source != sourceStored || !p.Writable {
		t.Errorf("set_point = %+v", p)
	}
	if doc.Devices[0].Alarms["alarm_hot"] != notReceived {
		t.Errorf("alarms = %v", doc.Devices[0].Alarms)
	}

	if res := r.app.handleStatus(context.Background(), map[string]interface{}{"format": "xml"}); !res.IsError {
		t.Error("format xml accepted")
	}
}

func TestStatusOfflineShowsNoReadings(t *testing.T) {
	r := startRig(t, nil)
	r.cloud.SendHardware(protocol.PinRoomTemp, "41.5")
	r.waitPin(protocol.PinRoomTemp, "41.5")
	r.cloud.SendDeviceOffline()
	r.waitOffline()
	out := r.status(nil)
	mustContain(t, out, "Controller OFFLINE", "cloud notification", "| v0 | room_temp | not received |", "| v4 | set_point | not received |")
	mustNotContain(t, out, "41.5", "41.998")
}

func TestDescribe(t *testing.T) {
	r := startRig(t, nil)
	out := text(r.app.handleDescribe(context.Background(), nil))
	for _, info := range protocol.PinTable {
		mustContain(t, out, "| v"+itoa(info.Pin)+" | "+info.Name+" |")
	}
	mustContain(t, out, "coolbot_set set_point", "33-50 °F", "coolbot_set power_on", "not offered")
	mustNotContain(t, out, "coolbot_disable power_off")

	ro := startRig(t, func(c *Config) { c.ReadOnly = true })
	out = text(ro.app.handleDescribe(context.Background(), nil))
	mustContain(t, out, "read-only")
	mustNotContain(t, out, "coolbot_set set_point")

	all := startRig(t, func(c *Config) { c.AllowDisable = true })
	out = text(all.app.handleDescribe(context.Background(), map[string]interface{}{"format": "json"}))
	mustContain(t, out, "coolbot_disable power_off", `"writable": true`)
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// --- writes ---

func setPoint(value float64, confirm bool) map[string]interface{} {
	args := map[string]interface{}{"action": "set_point", "value": value, "reason": "test: lower for the tulips"}
	if confirm {
		args["confirm"] = true
	}
	return args
}

func TestPreviewWritesNothing(t *testing.T) {
	r := startRig(t, nil)
	res := r.set(setPoint(40, false))
	if res.IsError {
		t.Fatalf("preview errored: %s", text(res))
	}
	mustContain(t, text(res), "PREVIEW. Nothing was written.", "Current value: 41.998 °F", "New value: 40 °F",
		"cloud's stored value", "confirm: true", "test: lower for the tulips", "Everything in the cooler is affected")
	// confirm: false is a preview too.
	args := setPoint(40, false)
	args["confirm"] = false
	mustContain(t, text(r.set(args)), "PREVIEW")
	if n := len(r.cloud.Writes()); n != 0 {
		t.Fatalf("%d writes reached the cloud on a preview", n)
	}
	e := r.lastAudit()
	if e.Outcome != "preview" || e.Sent || e.Confirmed || e.Old != "41.998" || e.New != "40" || e.Action != "set_point" {
		t.Fatalf("audit = %+v", e)
	}
}

func TestConfirmedWrite(t *testing.T) {
	r := startRig(t, nil)
	// The controller reports a set point slightly off the number asked for,
	// as the real one does (41.998 for 42).
	r.cloud.EchoAs(func(v string) string {
		if v == "40" {
			return "39.998"
		}
		return v
	})
	res := r.set(setPoint(40, true))
	if res.IsError {
		t.Fatalf("write errored: %s", text(res))
	}
	mustContain(t, text(res), "CONFIRMED. The controller reported set point = 39.998 °F")
	writes := r.cloud.Writes()
	if len(writes) != 1 || writes[0].Pin != protocol.PinSetPoint || writes[0].Value != "40" || writes[0].Target != "1001-0" {
		t.Fatalf("writes = %+v", writes)
	}
	e := r.lastAudit()
	if e.Outcome != "confirmed" || !e.Sent || !e.Confirmed || e.Old != "41.998" || e.New != "40" ||
		e.Reason != "test: lower for the tulips" || e.Time == "" || e.Pin == nil || *e.Pin != protocol.PinSetPoint {
		t.Fatalf("audit = %+v", e)
	}
	mustContain(t, r.status(nil), "| v4 | set_point | 39.998 °F | controller |")

	// Turning something on takes no value.
	res = r.set(map[string]interface{}{"action": "alerts_on", "reason": "test: alerts back on", "confirm": true})
	if res.IsError {
		t.Fatalf("alerts_on errored: %s", text(res))
	}
	mustContain(t, text(res), "CONFIRMED", "already has this value")
	if w := r.cloud.Writes()[1]; w.Pin != protocol.PinNotifyOn || w.Value != "1" {
		t.Fatalf("write = %+v", w)
	}
}

func TestRefusals(t *testing.T) {
	r := startRig(t, nil)
	reason := "test: refusals"
	for _, tc := range []struct {
		name string
		args map[string]interface{}
		want string
	}{
		{"below range", setPoint(32, true), "outside the allowed range 33-50"},
		{"above range", setPoint(51, true), "outside the allowed range 33-50"},
		{"absurd", setPoint(1e9, true), "outside the allowed range"},
		{"negative", setPoint(-40, true), "outside the allowed range"},
		{"step too large", setPoint(36, true), "more than the 5 °F allowed in one write"},
		{"too close to too-hot", setPoint(44.5, true), "below the too-hot threshold (45 °F)"},
		{"too close to too-cold", setPoint(38.5, true), "above the too-cold threshold (38 °F)"},
		{"text value", map[string]interface{}{"action": "set_point", "value": "40", "reason": reason, "confirm": true}, "must be a number"},
		{"NaN as text", map[string]interface{}{"action": "set_point", "value": "NaN", "reason": reason, "confirm": true}, "must be a number"},
		{"too precise", setPoint(40.55, true), "more than one decimal place"},
		{"no value", map[string]interface{}{"action": "set_point", "reason": reason, "confirm": true}, "value is required"},
		{"too-hot under set point", map[string]interface{}{"action": "too_hot_temp", "value": 42.5, "reason": reason, "confirm": true}, "at least 1 °F above the set point"},
		{"too-hot over max", map[string]interface{}{"action": "too_hot_temp", "value": 56.0, "reason": reason, "confirm": true}, "above the allowed maximum 55"},
		{"too-cold over set point", map[string]interface{}{"action": "too_cold_temp", "value": 41.5, "reason": reason, "confirm": true}, "at least 1 °F below the set point"},
		{"too-cold under min", map[string]interface{}{"action": "too_cold_temp", "value": 29.0, "reason": reason, "confirm": true}, "below the allowed minimum 30"},
		{"no reason", map[string]interface{}{"action": "set_point", "value": 40.0, "confirm": true}, "reason is required"},
		{"blank reason", map[string]interface{}{"action": "set_point", "value": 40.0, "reason": "  ", "confirm": true}, "reason is required"},
		{"unknown action", map[string]interface{}{"action": "defrost", "reason": reason, "confirm": true}, "action must be one of"},
		{"off through set", map[string]interface{}{"action": "power_off", "reason": reason, "confirm": true}, "action must be one of"},
		{"value on a switch", map[string]interface{}{"action": "power_on", "value": 0.0, "reason": reason, "confirm": true}, "takes no value"},
		{"confirm as text", map[string]interface{}{"action": "set_point", "value": 40.0, "reason": reason, "confirm": "true"}, "confirm must be true or false"},
		{"value not received", map[string]interface{}{"action": "sms_alerts_on", "reason": reason, "confirm": true}, "has not been received"},
		{"wrong device", map[string]interface{}{"action": "set_point", "value": 40.0, "reason": reason, "confirm": true, "device_id": 9.0}, "no device 9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(r.auditEntries())
			res := r.set(tc.args)
			if !res.IsError {
				t.Fatalf("accepted: %s", text(res))
			}
			mustContain(t, text(res), "REFUSED, nothing was written", tc.want)
			entries := r.auditEntries()
			if len(entries) != before+1 || entries[len(entries)-1].Outcome != "refused" || entries[len(entries)-1].Sent {
				t.Fatalf("audit after refusal = %+v", entries[before:])
			}
		})
	}
	if n := len(r.cloud.Writes()); n != 0 {
		t.Fatalf("%d writes reached the cloud from refused calls", n)
	}

	// The limits are checked on a preview as well.
	if res := r.set(setPoint(51, false)); !res.IsError {
		t.Errorf("preview of an out-of-range value accepted: %s", text(res))
	}
	// Accepted values at the edges.
	for _, args := range []map[string]interface{}{
		setPoint(44, false), setPoint(39, false),
		{"action": "too_hot_temp", "value": 43.0, "reason": reason},
		{"action": "too_cold_temp", "value": 40.9, "reason": reason},
	} {
		if res := r.set(args); res.IsError {
			t.Errorf("%v refused: %s", args, text(res))
		}
	}
}

// A threshold cannot be checked without the set point.
func TestThresholdNeedsSetPoint(t *testing.T) {
	// No profile re-read, or the set point would come back from the cloud's
	// pin storage as soon as the controller returned.
	r := startRig(t, func(c *Config) { c.ProfileRefresh = 0 })
	r.cloud.SendDeviceOffline()
	r.waitOffline()
	// Back online with only the threshold heard from.
	r.cloud.SendHardware(protocol.PinTooHotTemp, "45")
	r.waitPin(protocol.PinTooHotTemp, "45")
	res := r.set(map[string]interface{}{"action": "too_hot_temp", "value": 46.0, "reason": "test", "confirm": true})
	if !res.IsError {
		t.Fatalf("accepted: %s", text(res))
	}
	mustContain(t, text(res), "set point has not been received")
}

func TestOfflineRefusal(t *testing.T) {
	r := startRig(t, nil)
	r.cloud.SendDeviceOffline()
	r.waitOffline()
	for _, confirm := range []bool{false, true} {
		res := r.set(setPoint(40, confirm))
		if !res.IsError {
			t.Fatalf("accepted while offline: %s", text(res))
		}
		mustContain(t, text(res), "REFUSED", "controller is offline")
	}
	if n := len(r.cloud.Writes()); n != 0 {
		t.Fatalf("%d writes reached the cloud while offline", n)
	}
}

func TestReadBackTimeoutIsAFailure(t *testing.T) {
	r := startRig(t, func(c *Config) { c.ConfirmTimeout = 200 * time.Millisecond })
	r.cloud.OnWrite(cloudtest.WriteStoreOnly, 0)
	res := r.set(setPoint(40, true))
	if !res.IsError {
		t.Fatalf("an unconfirmed write was reported as success: %s", text(res))
	}
	mustContain(t, text(res), "NOT CONFIRMED. Treat this write as FAILED.", "the controller sent nothing for this setting",
		"cloud's stored value is now 40 °F", "may or may not have changed")
	e := r.lastAudit()
	if e.Outcome != "unconfirmed" || !e.Sent || e.Confirmed {
		t.Fatalf("audit = %+v", e)
	}
}

// The controller answers, but with the old value.
func TestReadBackOfAnotherValueIsAFailure(t *testing.T) {
	r := startRig(t, func(c *Config) { c.ConfirmTimeout = 200 * time.Millisecond })
	r.cloud.EchoAs(func(string) string { return "41.998" })
	res := r.set(setPoint(40, true))
	if !res.IsError {
		t.Fatalf("reported as success: %s", text(res))
	}
	mustContain(t, text(res), "NOT CONFIRMED", "last reported 41.998 °F, which is not the value written")
}

func TestCloudRefusalIsAFailure(t *testing.T) {
	r := startRig(t, nil)
	r.cloud.OnWrite(cloudtest.WriteRefuse, protocol.StatusDeviceNotInNetwork)
	res := r.set(setPoint(40, true))
	if !res.IsError {
		t.Fatalf("reported as success: %s", text(res))
	}
	mustContain(t, text(res), "FAILED: the cloud refused the write with status 7", "controller is offline")
	if e := r.lastAudit(); e.Outcome != "cloud_refused" || !e.Sent || e.Confirmed {
		t.Fatalf("audit = %+v", e)
	}
}

// --- read-only mode and the tool list ---

func toolNames(t *testing.T, a *app) []string {
	t.Helper()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := newServer(a).Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestToolListFollowsConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tweak func(*Config)
		want  string
	}{
		{"default", nil, "coolbot_describe coolbot_set coolbot_status"},
		{"read-only", func(c *Config) { c.ReadOnly = true }, "coolbot_describe coolbot_status"},
		{"read-only beats allow-disable", func(c *Config) { c.ReadOnly = true; c.AllowDisable = true }, "coolbot_describe coolbot_status"},
		{"disable enabled", func(c *Config) { c.AllowDisable = true }, "coolbot_describe coolbot_disable coolbot_set coolbot_status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := startRig(t, tc.tweak)
			if got := strings.Join(toolNames(t, r.app), " "); got != tc.want {
				t.Fatalf("tools = %q, want %q", got, tc.want)
			}
		})
	}
}

// Through the protocol: a tool call returns an error result, not an error.
func TestCallThroughMCP(t *testing.T) {
	r := startRig(t, nil)
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := newServer(r.app).Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "coolbot_status", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("status: %v %s", err, text(res))
	}
	mustContain(t, text(res), "Controller ONLINE")

	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "coolbot_set",
		Arguments: map[string]any{"action": "set_point", "value": 60, "reason": "test", "confirm": true}})
	if err != nil {
		t.Fatalf("a refusal came back as a protocol error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("accepted: %s", text(res))
	}
	mustContain(t, text(res), "REFUSED")
}

func TestReadOnlyRefusesEvenIfCalled(t *testing.T) {
	r := startRig(t, func(c *Config) { c.ReadOnly = true })
	res := r.set(setPoint(40, true))
	if !res.IsError {
		t.Fatalf("accepted: %s", text(res))
	}
	mustContain(t, text(res), "read-only")
	if n := len(r.cloud.Writes()); n != 0 {
		t.Fatalf("%d writes in read-only mode", n)
	}
}

// --- turning things off ---

func TestDisableIsOffByDefault(t *testing.T) {
	r := startRig(t, nil)
	res := r.disable(map[string]interface{}{"action": "power_off", "reason": "test", "confirm_action": "power_off"})
	if !res.IsError {
		t.Fatalf("accepted: %s", text(res))
	}
	mustContain(t, text(res), "COOLBOT_MCP_ALLOW_DISABLE")
	if n := len(r.cloud.Writes()); n != 0 {
		t.Fatalf("%d writes", n)
	}
}

func TestDisableNeedsItsOwnConfirmation(t *testing.T) {
	r := startRig(t, func(c *Config) { c.AllowDisable = true })
	args := func(confirm interface{}) map[string]interface{} {
		a := map[string]interface{}{"action": "power_off", "reason": "test: owner asked to shut down for cleaning"}
		if confirm != nil {
			a["confirm_action"] = confirm
		}
		return a
	}

	res := r.disable(args(nil))
	if res.IsError {
		t.Fatalf("preview errored: %s", text(res))
	}
	mustContain(t, text(res), "PREVIEW. Nothing was written.", "WARNING: THE COOLER STOPS COOLING", `confirm_action: "power_off"`)

	// coolbot_set's confirm does not carry over, and a wrong name is refused.
	a := args(nil)
	a["confirm"] = true
	mustContain(t, text(r.disable(a)), "PREVIEW")
	if res := r.disable(args("alerts_off")); !res.IsError {
		t.Fatalf("wrong confirm_action accepted: %s", text(res))
	}
	if n := len(r.cloud.Writes()); n != 0 {
		t.Fatalf("%d writes before confirmation", n)
	}

	res = r.disable(args("power_off"))
	if res.IsError {
		t.Fatalf("write errored: %s", text(res))
	}
	mustContain(t, text(res), "CONFIRMED", "WARNING: THE COOLER STOPS COOLING")
	writes := r.cloud.Writes()
	if len(writes) != 1 || writes[0].Pin != protocol.PinPowerOn || writes[0].Value != "0" {
		t.Fatalf("writes = %+v", writes)
	}
	if e := r.lastAudit(); e.Tool != toolDisable || e.Action != "power_off" || e.Old != "1" || e.New != "0" || !e.Confirmed {
		t.Fatalf("audit = %+v", e)
	}
}

// --- audit ---

func TestAuditFileIsAppendOnlyAndHoldsNoSecrets(t *testing.T) {
	r := startRig(t, nil)
	r.set(setPoint(40, false))
	r.set(setPoint(99, true))
	r.set(setPoint(40, true))
	raw, err := os.ReadFile(r.audit)
	if err != nil {
		t.Fatal(err)
	}
	mustNotContain(t, string(raw), testPassword, testToken, testEmail)
	entries := r.auditEntries()
	if len(entries) != 3 {
		t.Fatalf("%d entries, want 3:\n%s", len(entries), raw)
	}
	for i, want := range []string{"preview", "refused", "confirmed"} {
		if entries[i].Outcome != want || entries[i].Reason == "" || entries[i].Time == "" || entries[i].Tool != toolSet {
			t.Errorf("entry %d = %+v, want outcome %s", i, entries[i], want)
		}
	}
	info, _ := os.Stat(r.audit)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("audit file mode = %v", info.Mode().Perm())
	}
}

// A write whose audit line would be lost is not made.
func TestNoAuditNoWrite(t *testing.T) {
	r := startRig(t, func(c *Config) { c.AuditFile = filepath.Join(t.TempDir(), "missing-dir", "audit.log") })
	res := r.set(setPoint(40, true))
	if !res.IsError {
		t.Fatalf("accepted: %s", text(res))
	}
	mustContain(t, text(res), "audit file not writable")
	if n := len(r.cloud.Writes()); n != 0 {
		t.Fatalf("%d writes without an audit trail", n)
	}
}

// --- configuration ---

func TestLoadConfig(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	cfg, err := LoadConfig(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReadOnly || cfg.AllowDisable || cfg.SetPointMin != 33 || cfg.SetPointMax != 50 || cfg.SetPointMaxStep != 5 ||
		cfg.TooHotMax != 55 || cfg.TooColdMin != 30 || cfg.AlarmGapMin != 1 || cfg.ConfirmTimeout != 45*time.Second ||
		cfg.ProfileRefresh != 60*time.Second || cfg.StaleAfter != 0 || cfg.AuditFile != "" {
		t.Fatalf("defaults = %+v", cfg)
	}

	cfg, err = LoadConfig(env(map[string]string{
		"COOLBOT_MCP_READONLY": "true", "COOLBOT_MCP_SET_POINT_MIN": "34", "COOLBOT_MCP_SET_POINT_MAX": "45",
		"COOLBOT_MCP_CONFIRM_TIMEOUT": "90s", "COOLBOT_MCP_AUDIT_FILE": "/var/log/coolbot-audit.log",
	}))
	if err != nil || !cfg.ReadOnly || cfg.SetPointMin != 34 || cfg.SetPointMax != 45 || cfg.ConfirmTimeout != 90*time.Second ||
		cfg.AuditFile != "/var/log/coolbot-audit.log" {
		t.Fatalf("cfg = %+v, err = %v", cfg, err)
	}

	for name, m := range map[string]map[string]string{
		"bad bool":       {"COOLBOT_MCP_READONLY": "yes please"},
		"bad number":     {"COOLBOT_MCP_SET_POINT_MAX": "fifty"},
		"NaN":            {"COOLBOT_MCP_SET_POINT_MAX": "NaN"},
		"inverted range": {"COOLBOT_MCP_SET_POINT_MIN": "50", "COOLBOT_MCP_SET_POINT_MAX": "40"},
		"freezing":       {"COOLBOT_MCP_SET_POINT_MIN": "20"},
		"absurd max":     {"COOLBOT_MCP_SET_POINT_MAX": "120"},
		"bad duration":   {"COOLBOT_MCP_CONFIRM_TIMEOUT": "soon"},
		"zero step":      {"COOLBOT_MCP_SET_POINT_MAX_STEP": "0"},
	} {
		if _, err := LoadConfig(env(m)); err == nil {
			t.Errorf("%s: accepted %v", name, m)
		}
	}
}
