package main

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/datariot/coolbot-client/internal/client"
	"github.com/datariot/coolbot-client/internal/cloudtest"
	"github.com/datariot/coolbot-client/internal/protocol"
)

// fakePublisher records what would go to MQTT, in order.
type fakePublisher struct {
	mu       sync.Mutex
	messages []map[string]string // one entry per PublishReadings / PublishSingle call
}

func (p *fakePublisher) PublishReadings(readings map[string]string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	copied := make(map[string]string, len(readings))
	for k, v := range readings {
		copied[k] = v
	}
	p.messages = append(p.messages, copied)
	return nil
}

func (p *fakePublisher) PublishSingle(attribute, value string) error {
	return p.PublishReadings(map[string]string{attribute: value})
}

func (p *fakePublisher) all() []map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]map[string]string{}, p.messages...)
}

func (p *fakePublisher) last() map[string]string {
	all := p.all()
	if len(all) == 0 {
		return nil
	}
	return all[len(all)-1]
}

// knownTopics are the attributes that exist downstream. The mapper drops
// anything else, so the exporter must never invent one.
var knownTopics = map[string]bool{
	"online": true, "room_temp": true, "frost_temp": true, "set_point": true, "heater_on": true,
	"power_on": true, "status": true, "too_hot_temp": true, "too_cold_temp": true, "alarm_hot": true,
	"alarm_cold": true, "room_sensor_error": true, "fins_sensor_error": true, "heater_error": true, "rssi": true,
}

type rig struct {
	t     *testing.T
	cloud *cloudtest.Cloud
	cb    *client.Client
	pub   *fakePublisher
	exp   *exporter
}

// startRig wires a client on a fake cloud to an exporter with a fake
// publisher, the way main does, without the interval ticker: tests call
// publishAll for a tick.
func startRig(t *testing.T, opts ...client.Option) *rig {
	t.Helper()
	cloud := cloudtest.New(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	opts = append([]client.Option{client.WithURL(cloud.URL()), client.WithLogger(logger), client.WithProfileRefresh(0)}, opts...)
	cb := client.New("owner@example.com", "not-a-real-password", opts...)
	pub := &fakePublisher{}
	exp := &exporter{cb: cb, pub: pub, logger: logger}
	ctx, cancel := context.WithCancel(context.Background())
	if err := cb.Connect(ctx); err != nil {
		cancel()
		t.Fatalf("connect: %v", err)
	}
	cb.OnUpdate(exp.onUpdate)
	cb.OnStatusChange(exp.onStatusChange)
	exp.publishAll()
	go cb.Listen(ctx)
	t.Cleanup(func() {
		cancel()
		cb.Close()
		for _, m := range pub.all() {
			for topic := range m {
				if !knownTopics[topic] {
					t.Errorf("published unknown topic %q", topic)
				}
			}
		}
	})
	return &rig{t: t, cloud: cloud, cb: cb, pub: pub, exp: exp}
}

func (r *rig) waitLast(what string, want map[string]string) {
	r.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if reflect.DeepEqual(r.pub.last(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatalf("%s: last publish = %v, want %v (all: %v)", what, r.pub.last(), want, r.pub.all())
}

// healthy sends a room and a fins reading and waits for them to go out.
func (r *rig) healthy() {
	r.t.Helper()
	r.cloud.SendHardware(protocol.PinRoomTemp, "41.5")
	r.cloud.SendHardware(protocol.PinFinsTemp, "39.2")
	r.waitLast("fins reading", map[string]string{"frost_temp": "39.2"})
	r.exp.publishAll()
	want := map[string]string{"online": "1", "room_temp": "41.5", "frost_temp": "39.2", "set_point": "41.998", "too_hot_temp": "45"}
	if got := r.pub.last(); !reflect.DeepEqual(got, want) {
		r.t.Fatalf("healthy tick = %v, want %v", got, want)
	}
}

// assertOfflineTicks checks that interval ticks publish online=0 and
// nothing else: no last-known temperature, no online=1.
func (r *rig) assertOfflineTicks() {
	r.t.Helper()
	before := len(r.pub.all())
	for i := 0; i < 3; i++ {
		r.exp.publishAll()
	}
	for _, m := range r.pub.all()[before:] {
		if !reflect.DeepEqual(m, map[string]string{"online": "0"}) {
			r.t.Fatalf("tick while offline published %v", m)
		}
	}
}

var offline = map[string]string{"online": "0"}

// The defect: the controller loses power, the exporter's socket stays up.
// (a) the cloud sends a device-offline notice.
func TestOfflineNoticePublishesOnline0AtOnce(t *testing.T) {
	r := startRig(t)
	r.healthy()

	r.cloud.SendDeviceOffline()
	r.waitLast("after the offline notice, with no tick", offline)
	r.assertOfflineTicks()

	// Power returns: the first pin write brings it back, and only what has
	// arrived since is published. The 41.5 from before the outage is gone.
	r.cloud.SendHardware(protocol.PinRoomTemp, "58.3")
	r.waitLast("first reading after return", map[string]string{"room_temp": "58.3"})
	all := r.pub.all()
	if got, want := all[len(all)-2], (map[string]string{"online": "1", "room_temp": "58.3"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("return published %v, want %v", got, want)
	}
	r.exp.publishAll()
	if got, want := r.pub.last(), (map[string]string{"online": "1", "room_temp": "58.3"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("tick after return = %v, want %v", got, want)
	}
}

// (b) no notice; a profile refresh answers OFFLINE.
func TestProfileOfflinePublishesOnline0(t *testing.T) {
	r := startRig(t, client.WithProfileRefresh(40*time.Millisecond))
	r.healthy()

	r.cloud.SetStatus("OFFLINE")
	r.waitLast("after the profile said OFFLINE, with no tick", offline)
	r.assertOfflineTicks()

	// The cloud says ONLINE again: online=1 with the cloud's stored
	// settings, and no room temperature until the controller sends one.
	r.cloud.SetStatus("ONLINE")
	r.waitLast("after the profile said ONLINE, with no tick",
		map[string]string{"online": "1", "set_point": "41.998", "too_hot_temp": "45"})
}

// (c) no notice and the profile keeps saying ONLINE; the controller is
// just silent, and --stale-after is set.
func TestSilencePublishesOnline0(t *testing.T) {
	r := startRig(t, client.WithStaleAfter(150*time.Millisecond), client.WithProfileRefresh(40*time.Millisecond))
	r.healthy()
	r.waitLast("after the silence limit, with no tick", offline)
	r.assertOfflineTicks()
}

// Without --stale-after, silence alone keeps publishing: the default must
// not alarm on a healthy controller that is merely quiet.
func TestSilenceAloneKeepsPublishingByDefault(t *testing.T) {
	r := startRig(t)
	r.healthy()
	time.Sleep(300 * time.Millisecond)
	r.exp.publishAll()
	if got := r.pub.last(); got["online"] != "1" || got["room_temp"] != "41.5" {
		t.Fatalf("tick = %v", got)
	}
}

// The exporter's own connection dies: online=0 at once, as before but now
// without waiting for the interval.
func TestDisconnectPublishesOnline0(t *testing.T) {
	r := startRig(t)
	r.healthy()
	r.cb.MarkDisconnected()
	if got := r.pub.last(); !reflect.DeepEqual(got, offline) {
		t.Fatalf("after disconnect = %v", got)
	}
	r.assertOfflineTicks()
}
