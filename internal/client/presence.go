package client

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/datariot/coolbot-client/internal/protocol"
)

// Presence: whether the controller itself is reachable, during a session.
//
// The exporter's own socket to the cloud says nothing about the controller.
// When the controller loses power the socket stays up and the cloud simply
// stops forwarding pin writes; the first version kept the "ONLINE" it read
// at connect and republished the last readings with online=1 for as long as
// the outage lasted. Three signals now decide it, any one of which is
// enough to call the controller offline:
//
//  1. the cloud's own notifications (DEVICE_OFFLINE, HARDWARE_CONNECTED),
//  2. the device status in a profile re-read on the live connection,
//  3. optionally, silence: no HARDWARE message for longer than staleAfter.
//
// A HARDWARE pin write is proof of life and brings the device back.

// Reasons given in the transition log and in StatusChange.
const (
	ReasonCloudNotification = "cloud notification"
	ReasonProfileStatus     = "profile status"
	ReasonStaleness         = "staleness"
	ReasonHardware          = "hardware message"
	ReasonDisconnected      = "cloud connection lost"
)

// DefaultProfileRefresh is how often the device status is re-read from the
// cloud during a session.
const DefaultProfileRefresh = 60 * time.Second

// maxRefreshMisses is how many scheduled profile refreshes may go
// unanswered before the session is treated as dead and Listen returns, so
// the caller reconnects. A cloud that does not answer cannot vouch for the
// controller.
const maxRefreshMisses = 3

// StatusChange is one online/offline transition of a controller.
type StatusChange struct {
	DeviceID int
	Name     string
	Online   bool
	Reason   string
	// Silence is the time since the last HARDWARE message from the device
	// (or since connect, when none has arrived yet).
	Silence   time.Duration
	Timestamp time.Time
}

// Online reports whether the controller counts as reachable: the cloud says
// ONLINE and it has not gone silent past the staleness limit.
func (d DeviceState) Online() bool {
	return d.CloudStatus == "ONLINE" && !d.Stale
}

// WithProfileRefresh sets how often the profile is re-read during Listen to
// pick up the cloud's device status. Zero disables it.
func WithProfileRefresh(every time.Duration) Option {
	return func(c *Client) { c.profileRefresh = every }
}

// WithStaleAfter treats a controller that has sent no HARDWARE message for
// this long as offline. Zero (the default) disables it: nobody has measured
// how chatty a healthy controller is.
func WithStaleAfter(d time.Duration) Option {
	return func(c *Client) { c.staleAfter = d }
}

// WithURL replaces the WebSocket URL built from the server name. Tests use
// it to reach a local fake cloud over ws://.
func WithURL(url string) Option {
	return func(c *Client) { c.url = url }
}

// OnStatusChange registers a callback for online/offline transitions. It is
// called outside the client's lock, so it may call GetDevices.
func (c *Client) OnStatusChange(fn func(StatusChange)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statusCallbacks = append(c.statusCallbacks, fn)
}

// transition applies change to state and, when that flips Online(), logs the
// transition once with its reason and returns it. The caller holds c.mu and
// passes the result to dispatch after unlocking.
//
// Going offline empties Pins: the last-known values are not readings, and
// must not be republished when the device returns. After a return, Pins
// holds only what has arrived since (HARDWARE writes, and the cloud's pin
// storage from the next profile re-read, as at connect).
func (c *Client) transition(state *DeviceState, reason string, change func()) *StatusChange {
	before := state.Online()
	change()
	after := state.Online()
	if before == after {
		return nil
	}
	now := time.Now()
	silence := now.Sub(state.LastHardware)
	if after {
		c.logger.Info("controller online", "device", state.Name, "id", state.ID, "reason", reason,
			"offline_for", now.Sub(state.offlineSince).Round(time.Second), "was", state.OfflineReason)
		state.OfflineReason = ""
	} else {
		state.OfflineReason = reason
		state.offlineSince = now
		state.Pins = make(map[int]string)
		state.PinSeen = make(map[int]PinSeen)
		c.logger.Info("controller offline", "device", state.Name, "id", state.ID, "reason", reason,
			"silence", silence.Round(time.Millisecond), "stale_after", c.staleAfter)
	}
	return &StatusChange{
		DeviceID: state.ID, Name: state.Name, Online: after, Reason: reason,
		Silence: silence, Timestamp: now,
	}
}

// dispatch calls the status callbacks for each transition. Never call it
// with c.mu held.
func (c *Client) dispatch(changes []*StatusChange) {
	if len(changes) == 0 {
		return
	}
	c.mu.RLock()
	callbacks := append([]func(StatusChange){}, c.statusCallbacks...)
	c.mu.RUnlock()
	for _, ch := range changes {
		if ch == nil {
			continue
		}
		for _, cb := range callbacks {
			cb(*ch)
		}
	}
}

// parseTarget reads the "dashId-deviceId" a Blynk legacy server puts in
// front of app-side messages. A bare "dashId" (what docs/PROTOCOL.md shows
// for HARDWARE) gives hasDevice false.
func parseTarget(s string) (dash, device int, hasDevice bool) {
	d, dev, found := strings.Cut(strings.TrimSpace(s), "-")
	dash, err := strconv.Atoi(d)
	if err != nil {
		return 0, 0, false
	}
	if !found {
		return dash, 0, false
	}
	device, err = strconv.Atoi(dev)
	if err != nil {
		return dash, 0, false
	}
	return dash, device, true
}

// targets returns the devices a message is about. When the message names
// none we know (or names none at all), it is every device: the account has
// one controller, and for an offline notice that is the safe reading. exact
// says whether the message named a known device. The caller holds c.mu.
func (c *Client) targets(target string) (states []*DeviceState, exact bool) {
	dash, device, hasDevice := parseTarget(target)
	if hasDevice {
		for _, state := range c.devices {
			if state.ID == device && state.DashID == dash {
				states = append(states, state)
			}
		}
		if len(states) > 0 {
			return states, true
		}
	}
	for _, state := range c.devices {
		states = append(states, state)
	}
	return states, false
}

// handleDeviceOffline is the cloud saying the controller's connection to it
// is gone (Blynk legacy DEVICE_OFFLINE, body "dashId-deviceId").
func (c *Client) handleDeviceOffline(msg *protocol.Message) {
	target := ""
	if len(msg.Params) > 0 {
		target = msg.Params[0]
	}
	var changes []*StatusChange
	c.mu.Lock()
	states, exact := c.targets(target)
	if !exact {
		c.logger.Warn("device-offline notice names no known device; applying to all", "target", target)
	}
	for _, state := range states {
		changes = append(changes, c.transition(state, ReasonCloudNotification, func() {
			state.CloudStatus = "OFFLINE"
		}))
	}
	c.mu.Unlock()
	c.dispatch(changes)
}

// handleHardwareConnected is the cloud saying the controller logged in
// again (Blynk legacy HARDWARE_CONNECTED, body "dashId-deviceId"). It is
// believed only for a device it names, and the profile is re-read at once
// to confirm it and to pick up the cloud's pin storage.
func (c *Client) handleHardwareConnected(msg *protocol.Message) {
	target := ""
	if len(msg.Params) > 0 {
		target = msg.Params[0]
	}
	var changes []*StatusChange
	c.mu.Lock()
	states, exact := c.targets(target)
	if exact {
		for _, state := range states {
			changes = append(changes, c.transition(state, ReasonCloudNotification, func() {
				state.CloudStatus = "ONLINE"
			}))
		}
	} else {
		c.logger.Debug("hardware-connected notice names no known device; re-reading profile", "target", target)
	}
	c.mu.Unlock()
	c.dispatch(changes)
	c.refreshSoon()
}

// refreshSoon asks the refresh loop for a profile re-read now rather than
// at the next tick. It never blocks.
func (c *Client) refreshSoon() {
	select {
	case c.refreshNow <- struct{}{}:
	default:
	}
}

// requestProfile sends LOAD_PROFILE_GZIPPED on the live connection. The
// answer comes back through Listen's read loop (handleProfileRefresh), so
// pin writes and notices that arrive in between are handled, not skipped.
//
// scheduled is true for the periodic tick: an earlier request still
// unanswered then counts as a miss, and maxRefreshMisses of them in a row
// is an error (the session is dead). An extra request asked for by
// refreshSoon is skipped while one is pending.
func (c *Client) requestProfile(ctx context.Context, scheduled bool) error {
	c.mu.Lock()
	if c.refreshPending {
		if !scheduled {
			c.mu.Unlock()
			return nil
		}
		c.refreshMisses++
		misses := c.refreshMisses
		if misses >= maxRefreshMisses {
			c.mu.Unlock()
			return fmt.Errorf("profile refresh unanswered %d times", misses)
		}
		c.logger.Warn("profile refresh unanswered", "misses", misses)
	}
	id := c.nextMsgID()
	c.refreshPending = true
	c.refreshID = id
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, HeartbeatTimeout)
	defer cancel()
	if err := c.sendBinary(ctx, protocol.FormatMessage(protocol.CmdLoadProfileGZ, id)); err != nil {
		return fmt.Errorf("send profile refresh: %w", err)
	}
	return nil
}

// handleProfileRefresh takes the device statuses from a profile re-read.
// It does not rebuild the device states: Pins must keep meaning "received
// since the device was last seen online".
func (c *Client) handleProfileRefresh(msg *protocol.Message) {
	profile, err := c.parseProfile(msg.Body)
	if err != nil {
		// Leave the request pending: the next tick counts it as a miss.
		c.logger.Warn("profile refresh unreadable", "error", err)
		return
	}

	var changes []*StatusChange
	c.mu.Lock()
	if msg.MessageID != c.refreshID {
		c.logger.Debug("profile response with an unexpected message id", "got", msg.MessageID, "want", c.refreshID)
	}
	c.refreshPending = false
	c.refreshMisses = 0
	c.profile = profile
	c.profileGen++
	for _, dash := range profile.Dashboards {
		for _, dev := range dash.Devices {
			state, ok := c.devices[dev.ID]
			if !ok || state.DashID != dash.ID {
				c.logger.Debug("profile lists a device unknown at connect; ignored until reconnect", "id", dev.ID, "name", dev.Name)
				continue
			}
			status := dev.Status
			if status == "ONLINE" {
				changes = append(changes, c.transition(state, ReasonProfileStatus, func() {
					state.CloudStatus = status
				}))
			} else {
				if state.Online() {
					c.logger.Info("profile reports controller not online", "device", state.Name, "status", status,
						"disconnect_time", time.UnixMilli(dev.DisconnectTime).UTC().Format(time.RFC3339))
				}
				changes = append(changes, c.transition(state, ReasonProfileStatus, func() {
					state.CloudStatus = status
				}))
			}
			if state.Online() {
				// The cloud's stored pin values, as at connect, for pins
				// the controller has not sent. Never over a received value.
				c.fillFromPinsStorage(state, dash)
			}
		}
	}
	c.mu.Unlock()
	c.dispatch(changes)
}

// fillFromPinsStorage takes the dashboard's stored value for every pin the
// controller has not sent since it was last seen online: a pin missing from
// the state, or one whose value is itself a stored value (so a setting
// changed in the vendor app shows up here without waiting for the
// controller to repeat it). The caller holds c.mu.
func (c *Client) fillFromPinsStorage(state *DeviceState, dash Dashboard) {
	for key, val := range dash.PinsStorage {
		var devID, pin int
		if _, err := fmt.Sscanf(key, "%d-v%d", &devID, &pin); err != nil || devID != state.ID {
			continue
		}
		if state.PinSeen[pin].FromController {
			continue
		}
		if old, have := state.Pins[pin]; have && old == val {
			continue
		}
		last := state.LastUpdate
		c.applyPinValue(state, pin, val, false)
		state.LastUpdate = last
	}
}

// checkSilence marks a device stale when it has been silent longer than
// staleAfter. With staleAfter zero it does nothing.
func (c *Client) checkSilence(now time.Time) {
	if c.staleAfter <= 0 {
		return
	}
	var changes []*StatusChange
	c.mu.Lock()
	for _, state := range c.devices {
		if !state.Online() || now.Sub(state.LastHardware) <= c.staleAfter {
			continue
		}
		changes = append(changes, c.transition(state, ReasonStaleness, func() {
			state.Stale = true
		}))
	}
	c.mu.Unlock()
	c.dispatch(changes)
}

// reportSilence logs, at debug, the longest gap between HARDWARE messages
// since the last report, so --stale-after can be set from real data.
func (c *Client) reportSilence(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, state := range c.devices {
		longest := state.maxSilence
		if state.Online() {
			if s := now.Sub(state.LastHardware); s > longest {
				longest = s
			}
		}
		c.logger.Debug("longest silence between hardware messages", "device", state.Name, "id", state.ID,
			"window", c.silenceReport, "longest", longest.Round(time.Millisecond),
			"messages", state.hardwareCount, "online", state.Online())
		state.maxSilence = 0
		state.hardwareCount = 0
	}
}

// silenceCheckEvery is how often staleness is evaluated: often enough that
// the limit is overshot by at most a second.
func (c *Client) silenceCheckEvery() time.Duration {
	every := time.Second
	if c.staleAfter > 0 && c.staleAfter/4 < every {
		every = c.staleAfter / 4
	}
	if every < 10*time.Millisecond {
		every = 10 * time.Millisecond
	}
	return every
}
