package client

import (
	"context"
	"testing"
	"time"

	"github.com/datariot/coolbot-client/internal/cloudtest"
	"github.com/datariot/coolbot-client/internal/protocol"
)

func equals(want string) func(string) bool { return func(got string) bool { return got == want } }

func TestWritePinConfirmedByEcho(t *testing.T) {
	s := startSession(t)
	res := s.client.WritePin(context.Background(), cloudtest.DeviceID, protocol.PinSetPoint, "40", equals("40"), 2*time.Second)
	if res.Outcome != WriteConfirmed || res.Echo != "40" {
		t.Fatalf("result = %+v", res)
	}
	writes := s.cloud.Writes()
	if len(writes) != 1 || writes[0] != (cloudtest.Write{Target: "1001-0", Pin: protocol.PinSetPoint, Value: "40"}) {
		t.Fatalf("writes = %+v", writes)
	}
	if dev := s.device(); dev.Pins[protocol.PinSetPoint] != "40" || !dev.PinSeen[protocol.PinSetPoint].FromController {
		t.Fatalf("device = %+v", dev)
	}
}

func TestWritePinUnconfirmed(t *testing.T) {
	s := startSession(t, WithProfileRefresh(time.Hour))
	s.cloud.OnWrite(cloudtest.WriteStoreOnly, 0)
	res := s.client.WritePin(context.Background(), cloudtest.DeviceID, protocol.PinSetPoint, "40", equals("40"), 150*time.Millisecond)
	if res.Outcome != WriteUnconfirmed {
		t.Fatalf("result = %+v", res)
	}
	if !res.StoredKnown || res.StoredValue != "40" {
		t.Fatalf("stored value = %q (known %v), want 40 from the profile re-read", res.StoredValue, res.StoredKnown)
	}
}

// An echo of some other value is not a confirmation.
func TestWritePinWrongEcho(t *testing.T) {
	s := startSession(t)
	s.cloud.EchoAs(func(string) string { return "41.998" })
	res := s.client.WritePin(context.Background(), cloudtest.DeviceID, protocol.PinSetPoint, "40", equals("40"), 150*time.Millisecond)
	if res.Outcome != WriteUnconfirmed || res.Echo != "41.998" {
		t.Fatalf("result = %+v", res)
	}
}

func TestWritePinRefusedByCloud(t *testing.T) {
	s := startSession(t)
	s.cloud.OnWrite(cloudtest.WriteRefuse, protocol.StatusDeviceNotInNetwork)
	res := s.client.WritePin(context.Background(), cloudtest.DeviceID, protocol.PinSetPoint, "40", equals("40"), 2*time.Second)
	if res.Outcome != WriteRefused || res.RefusedStatus != protocol.StatusDeviceNotInNetwork {
		t.Fatalf("result = %+v", res)
	}
}

func TestWritePinNotSentWhenOffline(t *testing.T) {
	s := startSession(t)
	s.cloud.SendDeviceOffline()
	s.waitChanges(1)
	res := s.client.WritePin(context.Background(), cloudtest.DeviceID, protocol.PinSetPoint, "40", equals("40"), time.Second)
	if res.Outcome != WriteNotSent || res.Err == nil {
		t.Fatalf("result = %+v", res)
	}
	if n := len(s.cloud.Writes()); n != 0 {
		t.Fatalf("%d writes reached the cloud", n)
	}
}

// A setting changed elsewhere shows up from the profile when the controller
// has not sent that pin itself.
func TestStoredSettingFollowsProfile(t *testing.T) {
	s := startSession(t, WithProfileRefresh(30*time.Millisecond))
	s.cloud.SetStored(protocol.PinSetPoint, "38")
	s.waitPin(protocol.PinSetPoint, "38")
	if s.device().PinSeen[protocol.PinSetPoint].FromController {
		t.Fatal("stored value marked as from the controller")
	}
	// Once the controller has sent it, the stored value no longer wins.
	s.cloud.SendHardware(protocol.PinSetPoint, "39")
	s.waitPin(protocol.PinSetPoint, "39")
	before := s.cloud.ProfileRequests()
	waitFor(t, "refreshes", func() bool { return s.cloud.ProfileRequests() >= before+3 })
	if got := s.device().Pins[protocol.PinSetPoint]; got != "39" {
		t.Fatalf("set point = %q, want the controller's 39", got)
	}
}
