package metrics

import (
	"log/slog"
	"sync"

	"github.com/datariot/coolbot-client/internal/client"
	"github.com/datariot/coolbot-client/internal/protocol"
)

// periodicPins are the pins republished every interval, so a dashboard's
// "last hour" window always has a value even when nothing changed.
var periodicPins = []int{
	protocol.PinRoomTemp, protocol.PinFinsTemp, protocol.PinStatus, protocol.PinSetPoint,
	protocol.PinTooHotTemp, protocol.PinTooColdTemp, protocol.PinHeaterOn, protocol.PinPowerOn,
	protocol.PinAlarmHot, protocol.PinAlarmCold, protocol.PinRoomSensorError,
	protocol.PinFinsSensorError, protocol.PinHeaterError, protocol.PinRSSI,
}

// readingsPublisher is the part of the MQTT publisher the exporter uses.
type readingsPublisher interface {
	PublishReadings(readings map[string]string) error
	PublishSingle(attribute, value string) error
}

// Exporter turns client state into publishes. Its lock makes "read the
// state, publish it" one step: the interval ticker, the pin updates and the
// status transitions come from different goroutines, and without it a tick
// that read the state just before an offline transition could publish the
// old readings after the online=0.
type Exporter struct {
	mu     sync.Mutex
	cb     *client.Client
	pub    readingsPublisher
	logger *slog.Logger
}

// NewExporter publishes cb's state through pub. Register OnUpdate and
// OnStatusChange with the client, and call PublishAll every interval.
func NewExporter(cb *client.Client, pub readingsPublisher, logger *slog.Logger) *Exporter {
	return &Exporter{cb: cb, pub: pub, logger: logger}
}

// PublishAll publishes every device's periodic readings: only online=0 for
// a device that is not online.
func (e *Exporter) PublishAll() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, dev := range e.cb.GetDevices() {
		readings := periodicReadings(dev)
		if readings["online"] == "0" {
			// The controller is unreachable (the cloud says so, it has gone
			// silent, or we are not connected to the cloud): say so, and
			// say nothing else. The last-known values are not readings.
			readings = map[string]string{"online": "0"}
		}
		if err := e.pub.PublishReadings(readings); err != nil {
			e.logger.Error("failed to publish metrics", "error", err, "device", dev.Name)
		}
	}
}

// OnUpdate publishes one pin write as it arrives.
func (e *Exporter) OnUpdate(update client.DeviceUpdate) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.pub.PublishSingle(update.PinName, update.Value); err != nil {
		e.logger.Error("failed to publish update", "error", err, "pin", update.PinName)
	} else {
		e.logger.Debug("real-time update", "pin", update.PinName, "value", update.Value)
	}
}

// OnStatusChange publishes a transition at once: online=0 alone when the
// controller went away, online=1 and whatever has arrived since when it
// came back. The client has already logged the transition and its reason.
func (e *Exporter) OnStatusChange(client.StatusChange) {
	e.PublishAll()
}

// periodicReadings is what one interval publishes for a device: online, and
// every periodic pin that has actually been received since connect (or
// since the controller last came back: going offline empties Pins). A pin not
// yet heard from is left out rather than sent as zero (KB-1163).
func periodicReadings(dev client.DeviceState) map[string]string {
	online := "0"
	if dev.Online() {
		online = "1"
	}
	readings := map[string]string{"online": online}
	for _, pin := range periodicPins {
		if v, ok := dev.Pins[pin]; ok && v != "" {
			readings[protocol.PinName(pin)] = v
		}
	}
	return readings
}
