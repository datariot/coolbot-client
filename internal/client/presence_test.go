package client

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/datariot/coolbot-client/internal/cloudtest"
	"github.com/datariot/coolbot-client/internal/protocol"
)

// session is a client connected to a fake cloud, with Listen running.
type session struct {
	t         *testing.T
	cloud     *cloudtest.Cloud
	client    *Client
	listenErr chan error

	mu      sync.Mutex
	changes []StatusChange
}

func startSession(t *testing.T, opts ...Option) *session {
	t.Helper()
	cloud := cloudtest.New(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	opts = append([]Option{WithURL(cloud.URL()), WithLogger(logger), WithProfileRefresh(0)}, opts...)
	s := &session{t: t, cloud: cloud, client: New("owner@example.com", "not-a-real-password", opts...), listenErr: make(chan error, 1)}
	s.client.OnStatusChange(func(ch StatusChange) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.changes = append(s.changes, ch)
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.client.Connect(ctx); err != nil {
		cancel()
		t.Fatalf("connect: %v", err)
	}
	go func() { s.listenErr <- s.client.Listen(ctx) }()
	t.Cleanup(func() {
		cancel()
		s.client.Close()
	})
	return s
}

func (s *session) device() DeviceState {
	s.t.Helper()
	dev, ok := s.client.GetDevice(cloudtest.DeviceID)
	if !ok {
		s.t.Fatalf("no device %d", cloudtest.DeviceID)
	}
	return dev
}

func (s *session) statusChanges() []StatusChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]StatusChange{}, s.changes...)
}

// waitFor polls until cond holds, or fails the test.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (s *session) waitPin(pin int, value string) {
	s.t.Helper()
	waitFor(s.t, "pin "+protocol.PinName(pin)+"="+value, func() bool {
		return s.device().Pins[pin] == value
	})
}

func (s *session) waitChanges(n int) []StatusChange {
	s.t.Helper()
	waitFor(s.t, "status change", func() bool { return len(s.statusChanges()) >= n })
	return s.statusChanges()
}

func TestConnectReadsProfile(t *testing.T) {
	s := startSession(t)
	dev := s.device()
	if !dev.Online() || dev.DashID != cloudtest.DashID {
		t.Fatalf("device = %+v", dev)
	}
	if dev.Pins[protocol.PinSetPoint] != "41.998" {
		t.Fatalf("set point from pin storage = %q", dev.Pins[protocol.PinSetPoint])
	}
	if _, ok := dev.Pins[protocol.PinRoomTemp]; ok {
		t.Fatalf("room temp present before any hardware message")
	}
}

// (a) The cloud says the controller's connection dropped.
func TestDeviceOfflineNotice(t *testing.T) {
	s := startSession(t)
	s.cloud.SendHardware(protocol.PinRoomTemp, "41.5")
	s.waitPin(protocol.PinRoomTemp, "41.5")

	s.cloud.SendDeviceOffline()
	changes := s.waitChanges(1)
	if changes[0].Online || changes[0].Reason != ReasonCloudNotification {
		t.Fatalf("change = %+v", changes[0])
	}
	dev := s.device()
	if dev.Online() || dev.CloudStatus != "OFFLINE" || dev.OfflineReason != ReasonCloudNotification {
		t.Fatalf("device = %+v", dev)
	}
	if len(dev.Pins) != 0 {
		t.Fatalf("pins kept across offline: %v", dev.Pins)
	}

	// A second notice is not a second transition.
	s.cloud.SendDeviceOffline()
	// A pin write is proof of life.
	s.cloud.SendHardware(protocol.PinFinsTemp, "39.2")
	changes = s.waitChanges(2)
	if len(changes) != 2 || !changes[1].Online || changes[1].Reason != ReasonHardware {
		t.Fatalf("changes = %+v", changes)
	}
	dev = s.device()
	if !dev.Online() || dev.Pins[protocol.PinFinsTemp] != "39.2" {
		t.Fatalf("device = %+v", dev)
	}
	if _, ok := dev.Pins[protocol.PinRoomTemp]; ok {
		t.Fatalf("room temp from before the outage is back: %v", dev.Pins)
	}
}

func TestHardwareConnectedNotice(t *testing.T) {
	s := startSession(t)
	s.cloud.SendDeviceOffline()
	s.waitChanges(1)
	s.cloud.SendHardwareConnected()
	changes := s.waitChanges(2)
	if !changes[1].Online || changes[1].Reason != ReasonCloudNotification {
		t.Fatalf("change = %+v", changes[1])
	}
}

// (b) The cloud sends no notice; only the profile says OFFLINE.
func TestProfileRefreshOffline(t *testing.T) {
	s := startSession(t, WithProfileRefresh(40*time.Millisecond))
	s.cloud.SendHardware(protocol.PinRoomTemp, "41.5")
	s.waitPin(protocol.PinRoomTemp, "41.5")
	waitFor(t, "a refresh", func() bool { return s.cloud.ProfileRequests() >= 3 })
	if n := len(s.statusChanges()); n != 0 {
		t.Fatalf("%d transitions while the profile said ONLINE", n)
	}
	// The read loop still handles pin writes between refreshes.
	s.cloud.SendHardware(protocol.PinRoomTemp, "41.7")
	s.waitPin(protocol.PinRoomTemp, "41.7")

	s.cloud.SetStatus("OFFLINE")
	changes := s.waitChanges(1)
	if changes[0].Online || changes[0].Reason != ReasonProfileStatus {
		t.Fatalf("change = %+v", changes[0])
	}
	if dev := s.device(); dev.Online() || len(dev.Pins) != 0 {
		t.Fatalf("device = %+v", dev)
	}

	s.cloud.SetStatus("ONLINE")
	changes = s.waitChanges(2)
	if !changes[1].Online || changes[1].Reason != ReasonProfileStatus {
		t.Fatalf("change = %+v", changes[1])
	}
	dev := s.device()
	if dev.Pins[protocol.PinSetPoint] != "41.998" {
		t.Fatalf("set point not refilled from pin storage: %v", dev.Pins)
	}
	if _, ok := dev.Pins[protocol.PinRoomTemp]; ok {
		t.Fatalf("room temp from before the outage is back: %v", dev.Pins)
	}
	select {
	case err := <-s.listenErr:
		t.Fatalf("listen ended: %v", err)
	default:
	}
}

// A cloud that stops answering is a dead session: Listen returns and the
// caller reconnects.
func TestUnansweredRefreshEndsListen(t *testing.T) {
	s := startSession(t, WithProfileRefresh(30*time.Millisecond))
	s.cloud.AnswerProfiles(false)
	select {
	case err := <-s.listenErr:
		if err == nil {
			t.Fatal("listen returned nil")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listen still running with refreshes unanswered")
	}
	s.client.MarkDisconnected()
	changes := s.statusChanges()
	if len(changes) != 1 || changes[0].Online || changes[0].Reason != ReasonDisconnected {
		t.Fatalf("changes = %+v", changes)
	}
}

// (c) Nothing at all from the cloud: the controller just stops talking.
func TestSilence(t *testing.T) {
	s := startSession(t, WithStaleAfter(150*time.Millisecond), WithProfileRefresh(40*time.Millisecond))
	s.cloud.SendHardware(protocol.PinRoomTemp, "41.5")
	s.waitPin(protocol.PinRoomTemp, "41.5")

	changes := s.waitChanges(1)
	if changes[0].Online || changes[0].Reason != ReasonStaleness {
		t.Fatalf("change = %+v", changes[0])
	}
	if changes[0].Silence < 150*time.Millisecond {
		t.Fatalf("silence = %v, under the limit", changes[0].Silence)
	}

	// The profile still says ONLINE; that does not bring a silent
	// controller back. Only a pin write does.
	before := s.cloud.ProfileRequests()
	waitFor(t, "refreshes after stale", func() bool { return s.cloud.ProfileRequests() >= before+3 })
	if dev := s.device(); dev.Online() || !dev.Stale || len(dev.Pins) != 0 {
		t.Fatalf("device = %+v", dev)
	}
	if n := len(s.statusChanges()); n != 1 {
		t.Fatalf("%d transitions, want 1", n)
	}

	s.cloud.SendHardware(protocol.PinRoomTemp, "42.0")
	changes = s.waitChanges(2)
	if !changes[1].Online || changes[1].Reason != ReasonHardware {
		t.Fatalf("change = %+v", changes[1])
	}
}

// Staleness is off by default: silence alone changes nothing.
func TestSilenceIgnoredByDefault(t *testing.T) {
	s := startSession(t)
	s.cloud.SendHardware(protocol.PinRoomTemp, "41.5")
	s.waitPin(protocol.PinRoomTemp, "41.5")
	time.Sleep(300 * time.Millisecond)
	if dev := s.device(); !dev.Online() || dev.Pins[protocol.PinRoomTemp] != "41.5" {
		t.Fatalf("device = %+v", dev)
	}
	if n := len(s.statusChanges()); n != 0 {
		t.Fatalf("%d transitions", n)
	}
}

func TestParseTarget(t *testing.T) {
	for _, tc := range []struct {
		in           string
		dash, device int
		hasDevice    bool
	}{
		{"1001-0", 1001, 0, true},
		{"1001-2", 1001, 2, true},
		{"1001", 1001, 0, false},
		{"", 0, 0, false},
		{"x-1", 0, 0, false},
		{"1001-x", 1001, 0, false},
	} {
		dash, device, has := parseTarget(tc.in)
		if dash != tc.dash || device != tc.device || has != tc.hasDevice {
			t.Errorf("parseTarget(%q) = %d, %d, %v", tc.in, dash, device, has)
		}
	}
}
