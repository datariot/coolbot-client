package client

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/datariot/coolbot-client/internal/protocol"
)

// Writing a virtual pin, as the vendor app does when a setting is changed.
//
// None of this comes from captured traffic: docs/PROTOCOL.md records only
// messages the cloud sends. It is the Blynk legacy app protocol: the app
// sends HARDWARE with body "dashId-deviceId\0vw\0pin\0value"; the server
// stores the value and forwards it to the device, and answers nothing on
// success. It answers a RESPONSE carrying the request's message id only to
// refuse (7 = device not in network, 2 / 11 = illegal command, ...).
//
// The server's silence proves nothing, so a write counts as done only when
// the controller itself writes the pin back with the value asked for.

// WriteOutcome is how a pin write ended.
type WriteOutcome string

const (
	// WriteConfirmed: the controller sent the pin back with the new value.
	WriteConfirmed WriteOutcome = "confirmed"
	// WriteUnconfirmed: sent, but the controller did not send the new value
	// back in time. Whether it took effect is unknown.
	WriteUnconfirmed WriteOutcome = "unconfirmed"
	// WriteRefused: the cloud answered the write with an error status.
	WriteRefused WriteOutcome = "refused"
	// WriteNotSent: nothing reached the cloud.
	WriteNotSent WriteOutcome = "not_sent"
)

// WriteResult describes one pin write.
type WriteResult struct {
	Outcome WriteOutcome
	// Echo is the last value the controller sent for the pin while we
	// waited, whether or not it matched.
	Echo string
	// RefusedStatus is the cloud's response status when Outcome is
	// WriteRefused.
	RefusedStatus uint16
	// CloudAcked is true when the cloud answered the write with OK.
	CloudAcked bool
	// StoredValue is the cloud's stored value for the pin after an
	// unconfirmed write, when a profile re-read could be had. It shows what
	// the cloud recorded, not what the controller did.
	StoredValue string
	StoredKnown bool
	Waited      time.Duration
	Err         error
}

type pendingWrite struct {
	deviceID int
	pin      int
	echo     chan string
	response chan uint16
}

// WritePin sends value to a virtual pin of a device and waits up to timeout
// for the controller to write the pin back with a value that matches.
//
// It refuses (WriteNotSent) when there is no session or the controller is
// not online. It never changes the local state: Pins changes only when the
// controller or the cloud says so.
func (c *Client) WritePin(ctx context.Context, deviceID, pin int, value string, matches func(echo string) bool, timeout time.Duration) WriteResult {
	if !c.Connected() {
		return WriteResult{Outcome: WriteNotSent, Err: fmt.Errorf("not connected to the cloud")}
	}

	id := c.nextMsgID()
	w := &pendingWrite{deviceID: deviceID, pin: pin, echo: make(chan string, 16), response: make(chan uint16, 1)}

	c.mu.Lock()
	state, ok := c.devices[deviceID]
	if !ok {
		c.mu.Unlock()
		return WriteResult{Outcome: WriteNotSent, Err: fmt.Errorf("no device %d", deviceID)}
	}
	if !state.Online() {
		c.mu.Unlock()
		return WriteResult{Outcome: WriteNotSent, Err: fmt.Errorf("controller is offline")}
	}
	target := fmt.Sprintf("%d-%d", state.DashID, state.ID)
	if c.bareTarget {
		target = strconv.Itoa(state.DashID)
	}
	c.writes[id] = w
	gen := c.profileGen
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.writes, id)
		c.mu.Unlock()
	}()

	start := time.Now()
	sendCtx, cancel := context.WithTimeout(ctx, HeartbeatTimeout)
	err := c.sendBinary(sendCtx, protocol.FormatMessage(protocol.CmdHardware, id, target, "vw", strconv.Itoa(pin), value))
	cancel()
	if err != nil {
		return WriteResult{Outcome: WriteNotSent, Err: fmt.Errorf("send: %w", err)}
	}
	c.logger.Info("pin write sent", "device", deviceID, "pin", protocol.PinName(pin), "value", value, "msgID", id)

	res := WriteResult{Outcome: WriteUnconfirmed}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
wait:
	for {
		select {
		case echo := <-w.echo:
			res.Echo = echo
			if matches(echo) {
				res.Outcome = WriteConfirmed
				break wait
			}
		case status := <-w.response:
			if status == protocol.StatusOK {
				res.CloudAcked = true
				continue
			}
			res.Outcome = WriteRefused
			res.RefusedStatus = status
			break wait
		case <-timer.C:
			break wait
		case <-ctx.Done():
			res.Err = ctx.Err()
			break wait
		}
	}
	res.Waited = time.Since(start)

	if res.Outcome == WriteUnconfirmed && ctx.Err() == nil {
		res.StoredValue, res.StoredKnown = c.storedAfter(ctx, deviceID, pin, gen)
	}
	return res
}

// storedAfter re-reads the profile (when refreshing is on) and returns the
// cloud's stored value for a pin from a profile newer than gen.
func (c *Client) storedAfter(ctx context.Context, deviceID, pin, gen int) (string, bool) {
	if c.profileRefresh <= 0 {
		return "", false
	}
	c.refreshSoon()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		c.mu.RLock()
		fresh := c.profileGen > gen
		c.mu.RUnlock()
		if fresh {
			return c.StoredPin(deviceID, pin)
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-deadline.C:
			return "", false
		case <-tick.C:
		}
	}
}

// StoredPin is the cloud's stored value for a pin in the latest profile.
func (c *Client) StoredPin(deviceID, pin int) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	state, ok := c.devices[deviceID]
	if !ok || c.profile == nil {
		return "", false
	}
	for _, dash := range c.profile.Dashboards {
		if dash.ID != state.DashID {
			continue
		}
		v, ok := dash.PinsStorage[fmt.Sprintf("%d-v%d", deviceID, pin)]
		return v, ok
	}
	return "", false
}

// DeviceInfo is what the latest profile says about a device. The token is
// blanked: nothing outside the client needs it.
func (c *Client) DeviceInfo(deviceID int) (Device, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	state, ok := c.devices[deviceID]
	if !ok || c.profile == nil {
		return Device{}, false
	}
	for _, dash := range c.profile.Dashboards {
		if dash.ID != state.DashID {
			continue
		}
		for _, dev := range dash.Devices {
			if dev.ID == deviceID {
				dev.Token = ""
				return dev, true
			}
		}
	}
	return Device{}, false
}

// Run keeps a session going until ctx ends: connect (unless already
// connected), listen, and on any failure mark every controller offline,
// close, wait and connect again. onConnect is called after each connect,
// including a first one made by the caller.
func (c *Client) Run(ctx context.Context, onConnect func()) {
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		if !c.Connected() {
			if err := c.Connect(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				c.logger.Error("connect failed", "error", err, "retry_in", backoff)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < 5*time.Minute {
					backoff *= 2
				}
				continue
			}
		}
		backoff = 5 * time.Second
		if onConnect != nil {
			onConnect()
		}
		err := c.Listen(ctx)
		if ctx.Err() != nil {
			return
		}
		c.logger.Error("listen error; reconnecting", "error", err, "in", backoff)
		c.MarkDisconnected()
		c.Close()
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
}
