package main

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/datariot/coolbot-client/internal/client"
	"github.com/datariot/coolbot-client/internal/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	toolSet     = "coolbot_set"
	toolDisable = "coolbot_disable"
)

// settingDef is one thing a write tool can do.
type settingDef struct {
	action string
	pin    int
	label  string
	// temperature settings take a value; the others write a fixed one.
	temperature bool
	fixed       string
	consequence string
}

// setActions are the writes coolbot_set offers: temperatures, and turning
// things ON. Turning anything off is coolbot_disable.
var setActions = []settingDef{
	{action: "set_point", pin: protocol.PinSetPoint, label: "set point", temperature: true,
		consequence: "The controller will hold the room at the new temperature. Everything in the cooler is affected."},
	{action: "too_hot_temp", pin: protocol.PinTooHotTemp, label: "too-hot alert threshold", temperature: true,
		consequence: "The vendor's too-hot alert will fire at the new temperature. Raising it delays that alert."},
	{action: "too_cold_temp", pin: protocol.PinTooColdTemp, label: "too-cold alert threshold", temperature: true,
		consequence: "The vendor's too-cold alert will fire at the new temperature. Lowering it delays that alert."},
	{action: "power_on", pin: protocol.PinPowerOn, label: "power switch", fixed: "1",
		consequence: "The controller resumes cooling to the set point."},
	{action: "alerts_on", pin: protocol.PinNotifyOn, label: "vendor alerts", fixed: "1",
		consequence: "The vendor's alerts are enabled."},
	{action: "sms_alerts_on", pin: protocol.PinNotifySmsOn, label: "vendor SMS alerts", fixed: "1",
		consequence: "The vendor sends alerts by SMS."},
	{action: "email_alerts_on", pin: protocol.PinNotifyEmailOn, label: "vendor email alerts", fixed: "1",
		consequence: "The vendor sends alerts by email."},
	{action: "set_point_alerts_on", pin: protocol.PinNotifyOnSetPoint, label: "vendor set-point-change alert", fixed: "1",
		consequence: "The vendor alerts when the set point is changed."},
}

// disableActions are the writes that take protection away. They are their
// own tool, offered only when COOLBOT_MCP_ALLOW_DISABLE is set.
var disableActions = []settingDef{
	{action: "power_off", pin: protocol.PinPowerOn, label: "power switch", fixed: "0",
		consequence: "WARNING: THE COOLER STOPS COOLING. The room warms to the outside temperature until the power switch is turned on again. Crops in the cooler can be lost within hours."},
	{action: "alerts_off", pin: protocol.PinNotifyOn, label: "vendor alerts", fixed: "0",
		consequence: "WARNING: ALL VENDOR ALERTS STOP. Nobody is told by the vendor when the cooler is too hot, too cold or faulty."},
	{action: "sms_alerts_off", pin: protocol.PinNotifySmsOn, label: "vendor SMS alerts", fixed: "0",
		consequence: "WARNING: the vendor stops sending alerts by SMS. If SMS is how the owner is reached, alarms will go unseen."},
	{action: "email_alerts_off", pin: protocol.PinNotifyEmailOn, label: "vendor email alerts", fixed: "0",
		consequence: "WARNING: the vendor stops sending alerts by email."},
	{action: "set_point_alerts_off", pin: protocol.PinNotifyOnSetPoint, label: "vendor set-point-change alert", fixed: "0",
		consequence: "WARNING: the vendor no longer alerts when the set point is changed, which removes one check on writes made through this server."},
}

func actionNames(defs []settingDef) []string {
	names := make([]string, len(defs))
	for i, d := range defs {
		names[i] = d.action
	}
	return names
}

func findAction(defs []settingDef, action string) (settingDef, bool) {
	for _, d := range defs {
		if d.action == action {
			return d, true
		}
	}
	return settingDef{}, false
}

// writable says whether any offered write action targets a pin.
func (a *app) writable(pin int) bool {
	if a.cfg.ReadOnly {
		return false
	}
	for _, d := range setActions {
		if d.pin == pin {
			return true
		}
	}
	if a.cfg.AllowDisable {
		for _, d := range disableActions {
			if d.pin == pin {
				return true
			}
		}
	}
	return false
}

// tempTolerance is how far the controller's read-back may sit from the
// value written and still confirm it: the controller has been seen holding
// 41.998 for a set point of 42.
const tempTolerance = 0.05

func formatTemp(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// parseTempArg reads the value argument: a JSON number, finite, with at
// most one decimal place.
func parseTempArg(args map[string]interface{}) (float64, string) {
	raw, present := args["value"]
	if !present {
		return 0, "value is required for this action"
	}
	v, ok := raw.(float64)
	if !ok {
		return 0, "value must be a number (°F), not text"
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, "value must be a finite number"
	}
	rounded := math.Round(v*10) / 10
	if math.Abs(v-rounded) > 1e-9 {
		return 0, fmt.Sprintf("value %v has more than one decimal place; give it to the nearest 0.1 °F", v)
	}
	return rounded, ""
}

// currentNumber reads a pin of the device as a number.
func currentNumber(dev client.DeviceState, pin int) (float64, bool) {
	raw, ok := dev.Pins[pin]
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// checkTemperature applies the limits to a new temperature setting. It
// returns why the write is refused ("" when it is not) and notes for the
// preview about checks that could not be made.
func checkTemperature(cfg Config, def settingDef, dev client.DeviceState, current, next float64) (refusal string, notes []string) {
	setPoint, haveSetPoint := currentNumber(dev, protocol.PinSetPoint)
	tooHot, haveHot := currentNumber(dev, protocol.PinTooHotTemp)
	tooCold, haveCold := currentNumber(dev, protocol.PinTooColdTemp)

	switch def.pin {
	case protocol.PinSetPoint:
		if next < cfg.SetPointMin || next > cfg.SetPointMax {
			return fmt.Sprintf("set point %s °F is outside the allowed range %s-%s °F",
				formatTemp(next), formatTemp(cfg.SetPointMin), formatTemp(cfg.SetPointMax)), nil
		}
		if step := math.Abs(next - current); step > cfg.SetPointMaxStep+1e-9 {
			return fmt.Sprintf("a change of %.1f °F is more than the %s °F allowed in one write; move in smaller steps",
				step, formatTemp(cfg.SetPointMaxStep)), nil
		}
		if haveHot {
			if next > tooHot-cfg.AlarmGapMin+1e-9 {
				return fmt.Sprintf("set point %s °F would not stay at least %s °F below the too-hot threshold (%s °F); raise the threshold first",
					formatTemp(next), formatTemp(cfg.AlarmGapMin), formatTemp(tooHot)), nil
			}
		} else {
			notes = append(notes, "The too-hot threshold has not been received, so the set point could not be checked against it.")
		}
		if haveCold {
			if next < tooCold+cfg.AlarmGapMin-1e-9 {
				return fmt.Sprintf("set point %s °F would not stay at least %s °F above the too-cold threshold (%s °F); lower the threshold first",
					formatTemp(next), formatTemp(cfg.AlarmGapMin), formatTemp(tooCold)), nil
			}
		} else {
			notes = append(notes, "The too-cold threshold has not been received, so the set point could not be checked against it.")
		}
	case protocol.PinTooHotTemp:
		if !haveSetPoint {
			return "the set point has not been received, so the too-hot threshold cannot be checked against it", nil
		}
		if next < setPoint+cfg.AlarmGapMin-1e-9 {
			return fmt.Sprintf("too-hot threshold %s °F must be at least %s °F above the set point (%s °F)",
				formatTemp(next), formatTemp(cfg.AlarmGapMin), formatTemp(setPoint)), nil
		}
		if next > cfg.TooHotMax {
			return fmt.Sprintf("too-hot threshold %s °F is above the allowed maximum %s °F", formatTemp(next), formatTemp(cfg.TooHotMax)), nil
		}
	case protocol.PinTooColdTemp:
		if !haveSetPoint {
			return "the set point has not been received, so the too-cold threshold cannot be checked against it", nil
		}
		if next > setPoint-cfg.AlarmGapMin+1e-9 {
			return fmt.Sprintf("too-cold threshold %s °F must be at least %s °F below the set point (%s °F)",
				formatTemp(next), formatTemp(cfg.AlarmGapMin), formatTemp(setPoint)), nil
		}
		if next < cfg.TooColdMin {
			return fmt.Sprintf("too-cold threshold %s °F is below the allowed minimum %s °F", formatTemp(next), formatTemp(cfg.TooColdMin)), nil
		}
	default:
		return "no limits are defined for this setting", nil
	}
	return "", notes
}

// pickDevice resolves the optional device_id argument.
func (a *app) pickDevice(args map[string]interface{}) (client.DeviceState, string) {
	devices := a.devices()
	if len(devices) == 0 {
		return client.DeviceState{}, "no controller is known: the server has no session with the CoolBot cloud yet"
	}
	if raw, ok := args["device_id"]; ok {
		id, isNum := raw.(float64)
		if !isNum || id != math.Trunc(id) {
			return client.DeviceState{}, "device_id must be a whole number"
		}
		for _, dev := range devices {
			if dev.ID == int(id) {
				return dev, ""
			}
		}
		return client.DeviceState{}, fmt.Sprintf("no device %d", int(id))
	}
	if len(devices) > 1 {
		return client.DeviceState{}, "the account has more than one controller; device_id is required"
	}
	return devices[0], ""
}

// handleWrite is both write tools: validate, preview, and on confirmation
// write and wait for the controller's read-back. Every call leaves an
// audit line.
func (a *app) handleWrite(ctx context.Context, tool string, defs []settingDef, args map[string]interface{}) *mcp.CallToolResult {
	entry := AuditEntry{Tool: tool}
	entry.Action, _ = args["action"].(string)
	reason, _ := args["reason"].(string)
	reason = strings.TrimSpace(reason)
	if len(reason) > 500 {
		reason = reason[:500]
	}
	entry.Reason = reason

	refuse := func(format string, fmtArgs ...interface{}) *mcp.CallToolResult {
		entry.Outcome = "refused"
		entry.Detail = fmt.Sprintf(format, fmtArgs...)
		a.audit.record(entry)
		return errorResult("REFUSED, nothing was written: %s", entry.Detail)
	}

	if a.cfg.ReadOnly {
		return refuse("this server is read-only (COOLBOT_MCP_READONLY)")
	}
	if tool == toolDisable && !a.cfg.AllowDisable {
		return refuse("turning power or alerts off is not enabled on this server (COOLBOT_MCP_ALLOW_DISABLE)")
	}
	def, ok := findAction(defs, entry.Action)
	if !ok {
		return refuse("action must be one of: %s", strings.Join(actionNames(defs), ", "))
	}
	entry.Setting = def.label
	pin := def.pin
	entry.Pin = &pin
	if len(reason) < 3 {
		return refuse("reason is required: say why this change is being made; it goes in the audit log")
	}

	dev, problem := a.pickDevice(args)
	if problem != "" {
		return refuse("%s", problem)
	}
	id := dev.ID
	entry.DeviceID = &id
	entry.Device = dev.Name

	if !a.cb.Connected() {
		return refuse("the server has no session with the CoolBot cloud right now")
	}
	if !dev.Online() {
		return refuse("the controller is offline (%s); a write could not reach it", orDash(dev.OfflineReason))
	}
	currentRaw, have := dev.Pins[def.pin]
	if !have {
		return refuse("the current value of %s has not been received, so the change cannot be previewed or checked", def.label)
	}
	entry.Old = currentRaw

	var (
		newValue string
		matches  func(echo string) bool
		notes    []string
		unit     string
	)
	if def.temperature {
		unit = " °F"
		next, problem := parseTempArg(args)
		if problem != "" {
			return refuse("%s", problem)
		}
		current, ok := currentNumber(dev, def.pin)
		if !ok {
			return refuse("the current value of %s (%q) is not a number", def.label, currentRaw)
		}
		newValue = formatTemp(next)
		entry.New = newValue
		var refusal string
		if refusal, notes = checkTemperature(a.cfg, def, dev, current, next); refusal != "" {
			return refuse("%s", refusal)
		}
		matches = func(echo string) bool {
			got, err := strconv.ParseFloat(strings.TrimSpace(echo), 64)
			return err == nil && math.Abs(got-next) <= tempTolerance
		}
		if math.Abs(current-next) <= tempTolerance {
			notes = append(notes, "The new value equals the current one: this write changes nothing, and only tests the write path.")
		}
	} else {
		if _, given := args["value"]; given {
			return refuse("action %s takes no value", def.action)
		}
		newValue = def.fixed
		entry.New = newValue
		want, _ := strconv.ParseFloat(def.fixed, 64)
		matches = func(echo string) bool {
			got, err := strconv.ParseFloat(strings.TrimSpace(echo), 64)
			return err == nil && got == want
		}
		if current, ok := currentNumber(dev, def.pin); ok && current == want {
			notes = append(notes, "The setting already has this value: this write changes nothing.")
		}
	}

	source := "the cloud's stored value; the controller has not sent it this session"
	if seen := dev.PinSeen[def.pin]; seen.FromController {
		source = "from the controller, " + ageWords(a.now().Sub(seen.At).Seconds())
	}

	var b strings.Builder
	describe := func() {
		fmt.Fprintf(&b, "- Device: %s (device %d)\n", dev.Name, dev.ID)
		fmt.Fprintf(&b, "- Setting: %s (pin v%d, %s)\n", def.label, def.pin, protocol.PinName(def.pin))
		fmt.Fprintf(&b, "- Current value: %s%s (%s)\n", currentRaw, unit, source)
		fmt.Fprintf(&b, "- New value: %s%s\n", newValue, unit)
		fmt.Fprintf(&b, "- Consequence: %s\n", def.consequence)
		for _, note := range notes {
			fmt.Fprintf(&b, "- Note: %s\n", note)
		}
		fmt.Fprintf(&b, "- Reason given: %s\n", reason)
	}

	// The confirmation. coolbot_set takes confirm: true; coolbot_disable
	// wants the action's own name typed back.
	confirmed := false
	how := "confirm: true"
	if tool == toolDisable {
		typed, _ := args["confirm_action"].(string)
		confirmed = typed == def.action
		how = fmt.Sprintf("confirm_action: %q", def.action)
		if typed != "" && !confirmed {
			return refuse("confirm_action %q does not match the action %q", typed, def.action)
		}
	} else if raw, given := args["confirm"]; given {
		flag, isBool := raw.(bool)
		if !isBool {
			return refuse("confirm must be true or false")
		}
		confirmed = flag
	}

	if !confirmed {
		entry.Outcome = "preview"
		a.audit.record(entry)
		b.WriteString("PREVIEW. Nothing was written.\n\n")
		describe()
		fmt.Fprintf(&b, "\nTo make this change, call %s again with the same arguments and %s. "+
			"The write then counts as done only if the controller reports the new value back within %s.\n",
			tool, how, a.cfg.ConfirmTimeout)
		return textResult(b.String())
	}

	if !a.writeMu.TryLock() {
		return refuse("another write is in progress; wait for it to finish")
	}
	defer a.writeMu.Unlock()
	if err := a.audit.check(); err != nil {
		return refuse("%v; a write that cannot be audited is not made", err)
	}

	res := a.cb.WritePin(ctx, dev.ID, def.pin, newValue, matches, a.cfg.ConfirmTimeout)
	waited := res.Waited.Round(100 * time.Millisecond)
	switch res.Outcome {
	case client.WriteConfirmed:
		entry.Outcome, entry.Sent, entry.Confirmed = "confirmed", true, true
		entry.Detail = fmt.Sprintf("controller reported %s after %s", res.Echo, waited)
		a.audit.record(entry)
		fmt.Fprintf(&b, "CONFIRMED. The controller reported %s = %s%s, %s after the write.\n\n", def.label, res.Echo, unit, waited)
		describe()
		return textResult(b.String())

	case client.WriteNotSent:
		entry.Outcome = "not_sent"
		entry.Detail = fmt.Sprint(res.Err)
		a.audit.record(entry)
		return errorResult("FAILED, nothing was written: %v.", res.Err)

	case client.WriteRefused:
		entry.Outcome, entry.Sent = "cloud_refused", true
		entry.Detail = fmt.Sprintf("cloud answered status %d (%s)", res.RefusedStatus, statusWords(res.RefusedStatus))
		a.audit.record(entry)
		return errorResult("FAILED: the cloud refused the write with status %d (%s). The setting was not changed as far as the cloud says. "+
			"Check coolbot_status before trying again.", res.RefusedStatus, statusWords(res.RefusedStatus))

	default:
		entry.Outcome, entry.Sent = "unconfirmed", true
		last := "the controller sent nothing for this setting"
		if res.Echo != "" {
			last = fmt.Sprintf("the controller last reported %s%s, which is not the value written", res.Echo, unit)
		}
		stored := "The cloud's stored value could not be re-read."
		if res.StoredKnown {
			stored = fmt.Sprintf("The cloud's stored value is now %s%s; that is the cloud's record, not proof the controller applied it.", res.StoredValue, unit)
		}
		entry.Detail = fmt.Sprintf("no matching read-back in %s; %s; cloud stored %q (known %v)", waited, last, res.StoredValue, res.StoredKnown)
		if res.Err != nil {
			entry.Detail += "; " + res.Err.Error()
		}
		a.audit.record(entry)
		return errorResult("NOT CONFIRMED. Treat this write as FAILED.\n\n"+
			"%s = %s%s was sent, but in %s %s. %s\n\n"+
			"The setting may or may not have changed. Do not assume either, and do not simply repeat the write: "+
			"read coolbot_status, and have the owner check the vendor app or the controller's display.",
			def.label, newValue, unit, waited, last, stored)
	}
}

// statusWords names the Blynk response codes a write can be refused with.
func statusWords(status uint16) string {
	switch status {
	case protocol.StatusIllegalCommand:
		return "illegal command"
	case protocol.StatusNotAuthenticated:
		return "not authenticated"
	case protocol.StatusNotAllowed:
		return "not allowed"
	case protocol.StatusDeviceNotInNetwork:
		return "device not in network: the controller is offline"
	case protocol.StatusNoActiveDevice:
		return "no active device"
	case protocol.StatusIllegalCommandBody:
		return "illegal command body"
	case protocol.StatusDeviceWentOffline:
		return "device went offline"
	case protocol.StatusServerError:
		return "server error"
	case protocol.StatusQuotaLimit:
		return "quota limit: too many messages"
	}
	return "unknown status"
}
