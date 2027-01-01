package main

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/datariot/coolbot-client/internal/client"
	"github.com/datariot/coolbot-client/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// app is the MCP server's state: one client, so one session with the
// CoolBot cloud for the whole process.
type app struct {
	cb      *client.Client
	cfg     Config
	audit   *auditLog
	logger  *slog.Logger
	now     func() time.Time
	writeMu sync.Mutex // one write at a time
}

func newApp(cb *client.Client, cfg Config, logger *slog.Logger) *app {
	return &app{cb: cb, cfg: cfg, audit: newAuditLog(logger, cfg.AuditFile), logger: logger, now: time.Now}
}

func (a *app) devices() []client.DeviceState {
	devices := a.cb.GetDevices()
	sort.Slice(devices, func(i, j int) bool { return devices[i].ID < devices[j].ID })
	return devices
}

const serverInstructions = `CoolBot MCP server: the walk-in cooler's CoolBot Pro controller, read and (unless read-only) written through the vendor cloud.

Reading:
- coolbot_status: every pin with its value, where it came from and how old it is; online/offline; alarms and faults in plain words.
- coolbot_describe: the pin table, which settings can be written and within what limits.

A value marked "not received" has not arrived this session: never fill it in from memory. A "cloud stored" value is a saved setting, not a live reading. When the controller is OFFLINE there are no readings at all.

Writing (absent when the server is read-only):
- coolbot_set: set point, too-hot and too-cold alert thresholds, and turning power or alerts ON.
- coolbot_disable (only when enabled): turning the cooler's power or the vendor's alerts OFF.

Every write needs a reason, is previewed first, and is made only on an explicit confirmation. A write is done only when the result says CONFIRMED: the controller reported the new value back. NOT CONFIRMED means failed or unknown; do not repeat it blindly. The cooler holds a crop: change one thing at a time and read coolbot_status afterwards.`

// newServer builds the MCP server and registers the tools the
// configuration allows. With ReadOnly no write tool exists, so tools/list
// does not show one.
func newServer(a *app) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "coolbot-mcp", Version: "1.0.0"},
		&mcp.ServerOptions{Instructions: serverInstructions})

	formatProp := map[string]interface{}{"type": "string", "enum": []string{"markdown", "json"}, "description": "Default markdown"}
	deviceProp := map[string]interface{}{"type": "number", "description": "Device ID; only needed when the account has more than one controller"}

	server.AddTool(&mcp.Tool{
		Name: "coolbot_status",
		Description: "Current state of the CoolBot controller(s): online or offline and why, status word, the five alarm/fault flags, " +
			"Wi-Fi signal, firmware and hardware, and every pin with its value, source (controller or cloud-stored setting) and age. " +
			"A pin not received this session reads 'not received'. Read-only.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"device_id": deviceProp,
				"format":    formatProp,
			},
		},
	}, a.tool(a.handleStatus))

	server.AddTool(&mcp.Tool{
		Name: "coolbot_describe",
		Description: "The CoolBot pin table: every virtual pin, its name, meaning, unit and kind (reading, setting, alarm, info, unknown), " +
			"which ones this server can write and the limits it enforces. Read-only; needs no connection.",
		InputSchema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{"format": formatProp},
		},
	}, a.tool(a.handleDescribe))

	if a.cfg.ReadOnly {
		return server
	}

	reasonProp := map[string]interface{}{"type": "string", "description": "Why the change is being made. Required; recorded in the audit log."}
	server.AddTool(&mcp.Tool{
		Name: toolSet,
		Description: fmt.Sprintf("Change a CoolBot setting. Actions: set_point, too_hot_temp, too_cold_temp (each with value in °F, to 0.1), "+
			"and power_on, alerts_on, sms_alerts_on, email_alerts_on, set_point_alerts_on (no value). "+
			"Without confirm: true it only previews (current value, new value, consequence) and writes nothing. "+
			"With confirm: true it writes and waits up to %s for the controller to report the new value back: "+
			"CONFIRMED means done, NOT CONFIRMED means failed or unknown. Refused when the controller is offline, when the "+
			"current value has not been received, or outside the limits (see coolbot_describe). This cannot turn anything off.",
			a.cfg.ConfirmTimeout),
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"action":    map[string]interface{}{"type": "string", "enum": actionNames(setActions)},
				"value":     map[string]interface{}{"type": "number", "description": "New temperature in °F, for set_point, too_hot_temp and too_cold_temp"},
				"reason":    reasonProp,
				"confirm":   map[string]interface{}{"type": "boolean", "description": "true to write; omitted or false to preview"},
				"device_id": deviceProp,
			},
			"required": []string{"action", "reason"},
		},
	}, a.tool(func(ctx context.Context, args map[string]interface{}) *mcp.CallToolResult {
		return a.handleWrite(ctx, toolSet, setActions, args)
	}))

	if a.cfg.AllowDisable {
		server.AddTool(&mcp.Tool{
			Name: toolDisable,
			Description: "DANGEROUS: turn the cooler's power switch OFF (the room stops being cooled) or turn the vendor's alerts OFF. " +
				"Actions: power_off, alerts_off, sms_alerts_off, email_alerts_off, set_point_alerts_off. " +
				"Without confirm_action it only previews, with a warning. To act, repeat the call with confirm_action set to the " +
				"action's own name. Only use it when the owner has asked for exactly this. The same read-back rule as coolbot_set applies.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"action":         map[string]interface{}{"type": "string", "enum": actionNames(disableActions)},
					"reason":         reasonProp,
					"confirm_action": map[string]interface{}{"type": "string", "description": "Repeat the action name to carry it out; omit to preview"},
					"device_id":      deviceProp,
				},
				"required": []string{"action", "reason"},
			},
		}, a.tool(func(ctx context.Context, args map[string]interface{}) *mcp.CallToolResult {
			return a.handleWrite(ctx, toolDisable, disableActions, args)
		}))
	}
	return server
}

// tool adapts a handler to the SDK: arguments parsed, errors as results.
func (a *app) tool(handle func(ctx context.Context, args map[string]interface{}) *mcp.CallToolResult) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, errResult := parseArgs(req.Params.Arguments)
		if errResult != nil {
			return errResult, nil
		}
		return handle(ctx, args), nil
	}
}

func wantJSON(args map[string]interface{}) (bool, *mcp.CallToolResult) {
	switch format, _ := args["format"].(string); format {
	case "", "markdown":
		return false, nil
	case "json":
		return true, nil
	default:
		return false, errorResult("format must be markdown or json")
	}
}

func (a *app) handleStatus(ctx context.Context, args map[string]interface{}) *mcp.CallToolResult {
	asJSON, errResult := wantJSON(args)
	if errResult != nil {
		return errResult
	}
	devices := a.devices()
	if len(devices) == 0 {
		return errorResult("No controller is known: the server has not been able to log in to the CoolBot cloud yet. " +
			"There are no readings. Check the server's log and its COOLBOT_EMAIL / COOLBOT_PASSWORD.")
	}
	if _, given := args["device_id"]; given {
		dev, problem := a.pickDevice(args)
		if problem != "" {
			return errorResult("%s", problem)
		}
		devices = []client.DeviceState{dev}
	}
	now := a.now()
	views := make([]deviceView, 0, len(devices))
	for _, dev := range devices {
		views = append(views, a.buildDeviceView(dev, now))
	}
	if asJSON {
		return jsonResult(map[string]interface{}{
			"as_of":     now.UTC().Format(time.RFC3339),
			"read_only": a.cfg.ReadOnly,
			"devices":   views,
		})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# CoolBot status, %s\n\n", now.UTC().Format(time.RFC3339))
	for _, view := range views {
		b.WriteString(renderDeviceView(view))
		b.WriteString("\n")
	}
	return textResult(b.String())
}

// pinDescription is one row of coolbot_describe.
type pinDescription struct {
	Pin        int      `json:"pin"`
	Name       string   `json:"name"`
	VendorName string   `json:"vendor_name,omitempty"`
	Kind       string   `json:"kind"`
	Type       string   `json:"type"`
	Unit       string   `json:"unit,omitempty"`
	Meaning    string   `json:"meaning"`
	Writable   bool     `json:"writable"`
	Actions    []string `json:"actions,omitempty"`
	Limits     string   `json:"limits,omitempty"`
}

func (a *app) describePins() []pinDescription {
	limits := map[int]string{
		protocol.PinSetPoint: fmt.Sprintf("%s-%s °F; at most %s °F per write; at least %s °F inside both alert thresholds",
			formatTemp(a.cfg.SetPointMin), formatTemp(a.cfg.SetPointMax), formatTemp(a.cfg.SetPointMaxStep), formatTemp(a.cfg.AlarmGapMin)),
		protocol.PinTooHotTemp: fmt.Sprintf("at least %s °F above the set point; at most %s °F",
			formatTemp(a.cfg.AlarmGapMin), formatTemp(a.cfg.TooHotMax)),
		protocol.PinTooColdTemp: fmt.Sprintf("at least %s °F below the set point; at least %s °F",
			formatTemp(a.cfg.AlarmGapMin), formatTemp(a.cfg.TooColdMin)),
	}
	rows := make([]pinDescription, 0, len(protocol.PinTable))
	for _, info := range protocol.PinTable {
		row := pinDescription{Pin: info.Pin, Name: info.Name, VendorName: info.Vendor, Kind: string(info.Kind),
			Type: info.Type, Unit: info.Unit, Meaning: info.Meaning}
		if !a.cfg.ReadOnly {
			for _, def := range setActions {
				if def.pin == info.Pin {
					row.Actions = append(row.Actions, toolSet+" "+def.action)
				}
			}
			if a.cfg.AllowDisable {
				for _, def := range disableActions {
					if def.pin == info.Pin {
						row.Actions = append(row.Actions, toolDisable+" "+def.action)
					}
				}
			}
		}
		row.Writable = len(row.Actions) > 0
		if row.Writable {
			row.Limits = limits[info.Pin]
		}
		rows = append(rows, row)
	}
	return rows
}

func (a *app) handleDescribe(ctx context.Context, args map[string]interface{}) *mcp.CallToolResult {
	asJSON, errResult := wantJSON(args)
	if errResult != nil {
		return errResult
	}
	rows := a.describePins()
	mode := "writes enabled"
	switch {
	case a.cfg.ReadOnly:
		mode = "read-only: no setting can be written"
	case !a.cfg.AllowDisable:
		mode = "writes enabled; turning power or alerts off is not offered"
	}
	if asJSON {
		return jsonResult(map[string]interface{}{
			"mode":                    mode,
			"read_only":               a.cfg.ReadOnly,
			"disable_enabled":         a.cfg.AllowDisable && !a.cfg.ReadOnly,
			"confirm_timeout_seconds": a.cfg.ConfirmTimeout.Seconds(),
			"pins":                    rows,
		})
	}
	var b strings.Builder
	b.WriteString("# CoolBot pins\n\n")
	fmt.Fprintf(&b, "Mode: %s.\n\n", mode)
	b.WriteString("The CoolBot has no compressor or humidity reading: it runs the air conditioner by warming the AC's own sensor, so `heater_on` is its call for cooling. " +
		"Alarm pins read > 0 when raised (the controller writes 255).\n\n")
	b.WriteString("| Pin | Name | Kind | Type | Unit | Meaning | Write with | Limits |\n|---|---|---|---|---|---|---|---|\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "| v%d | %s | %s | %s | %s | %s | %s | %s |\n", r.Pin, r.Name, r.Kind, r.Type, orDash(r.Unit), r.Meaning,
			orDash(strings.Join(r.Actions, ", ")), orDash(r.Limits))
	}
	b.WriteString("\nSettings without a write action (`fins_set_temp`, `heater_delay`) are left read-only on purpose: their scale and safe range are not known.\n")
	if !a.cfg.ReadOnly {
		fmt.Fprintf(&b, "\nA write is previewed first, needs a reason, and counts as done only when the controller reports the new value back within %s.\n", a.cfg.ConfirmTimeout)
	}
	return textResult(b.String())
}
