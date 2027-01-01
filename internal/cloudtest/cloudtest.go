// Package cloudtest is a fake CoolBot cloud for tests: a local WebSocket
// server that speaks just enough of the Blynk protocol for the client to
// log in, load a profile with one controller, and listen.
//
// It is built from docs/PROTOCOL.md and the Blynk legacy server's behaviour,
// not from a capture of the vendor cloud. A test that passes here shows the
// client handles these messages, not that the cloud sends them.
package cloudtest

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/datariot/coolbot-client/internal/protocol"
)

// The one dashboard and controller the fake account has.
const (
	DashID   = 1001
	DeviceID = 0
)

// Cloud is the fake server.
type Cloud struct {
	t   testing.TB
	srv *httptest.Server

	mu              sync.Mutex
	conn            *websocket.Conn
	status          string
	pinsStorage     map[string]string
	answerProfiles  bool
	profileRequests int
	logins          int
}

// New starts a fake cloud whose controller is ONLINE, with a set point and
// a too-hot threshold in the pin storage and (like the real profile) no
// room or fins reading.
func New(t testing.TB) *Cloud {
	c := &Cloud{
		t:      t,
		status: "ONLINE",
		pinsStorage: map[string]string{
			fmt.Sprintf("%d-v%d", DeviceID, protocol.PinSetPoint):   "41.998",
			fmt.Sprintf("%d-v%d", DeviceID, protocol.PinTooHotTemp): "45",
		},
		answerProfiles: true,
	}
	c.srv = httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.srv.Close)
	return c
}

// URL is the ws:// address to give the client.
func (c *Cloud) URL() string {
	return "ws" + strings.TrimPrefix(c.srv.URL, "http")
}

// SetStatus changes what later profile responses say about the controller.
// It sends nothing: a cloud that only updates its records.
func (c *Cloud) SetStatus(status string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status = status
}

// AnswerProfiles turns profile responses off or on.
func (c *Cloud) AnswerProfiles(answer bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answerProfiles = answer
}

// ProfileRequests is how many LOAD_PROFILE_GZIPPED requests have arrived.
func (c *Cloud) ProfileRequests() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.profileRequests
}

// Logins is how many LOGINs have been accepted.
func (c *Cloud) Logins() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.logins
}

// SendHardware sends a controller pin write, as the cloud forwards it.
func (c *Cloud) SendHardware(pin int, value string) {
	c.Send(protocol.FormatMessage(protocol.CmdHardware, 7778,
		target(), "vw", strconv.Itoa(pin), value))
}

// SendDeviceOffline sends the Blynk legacy DEVICE_OFFLINE notice.
func (c *Cloud) SendDeviceOffline() {
	c.Send(protocol.FormatMessage(protocol.CmdDeviceOffline, 0, target()))
}

// SendHardwareConnected sends the Blynk legacy HARDWARE_CONNECTED notice.
func (c *Cloud) SendHardwareConnected() {
	c.Send(protocol.FormatMessage(protocol.CmdHardwareConnected, 0, target()))
}

// Send writes raw bytes to the connected client.
func (c *Cloud) Send(data []byte) {
	c.t.Helper()
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		c.t.Fatalf("cloudtest: no client connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageBinary, data); err != nil {
		c.t.Errorf("cloudtest: write: %v", err)
	}
}

// Drop closes the client's connection from the server side.
func (c *Cloud) Drop() {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn != nil {
		conn.Close(websocket.StatusGoingAway, "dropped")
	}
}

func target() string { return fmt.Sprintf("%d-%d", DashID, DeviceID) }

func (c *Cloud) serve(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	ctx := r.Context()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		msg, err := protocol.ParseMessage(data)
		if err != nil {
			continue
		}
		var reply []byte
		switch msg.Command {
		case protocol.CmdLogin:
			c.mu.Lock()
			c.conn = conn
			c.logins++
			c.mu.Unlock()
			reply = protocol.FormatResponse(msg.MessageID, protocol.StatusOK)
		case protocol.CmdPing:
			reply = protocol.FormatResponse(msg.MessageID, protocol.StatusOK)
		case protocol.CmdLoadProfileGZ:
			c.mu.Lock()
			c.profileRequests++
			answer := c.answerProfiles
			body := c.profileLocked()
			c.mu.Unlock()
			if !answer {
				continue
			}
			reply = append(protocol.FormatMessage(protocol.CmdLoadProfileGZ, msg.MessageID), body...)
		default:
			continue
		}
		if err := conn.Write(ctx, websocket.MessageBinary, reply); err != nil {
			return
		}
	}
}

// profileLocked is the zlib-compressed profile JSON, as the cloud sends it.
func (c *Cloud) profileLocked() []byte {
	profile := map[string]any{
		"dashBoards": []any{map[string]any{
			"id":   DashID,
			"name": "CoolBot",
			"devices": []any{map[string]any{
				"id":             DeviceID,
				"name":           "CoolBot",
				"boardType":      "ESP8266",
				"token":          "0123456789abcdef0123456789abcdef",
				"connectionType": "WI_FI",
				"status":         c.status,
				"disconnectTime": 1769824786398,
				"connectTime":    1769828523150,
			}},
			"pinsStorage": c.pinsStorage,
		}},
	}
	raw, err := json.Marshal(profile)
	if err != nil {
		panic(err)
	}
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	zw.Write(raw)
	zw.Close()
	return buf.Bytes()
}
