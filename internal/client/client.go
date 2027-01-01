// Package client provides a WebSocket client for CoolBot Pro devices.
package client

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/datariot/coolbot-client/internal/protocol"
)

const (
	DefaultServer    = "cbws.storeitcold.com"
	DefaultWSPath    = "/websocket"
	HeartbeatTimeout = 10 * time.Second
	ReadTimeout      = 30 * time.Second
)

// Client is a CoolBot Pro WebSocket client.
type Client struct {
	server      string
	credentials *protocol.Credentials
	connMu      sync.Mutex // guards conn: writes come from other goroutines than the one that reconnects
	conn        *websocket.Conn
	connected   atomic.Bool
	msgID       atomic.Uint32
	logger      *slog.Logger

	url            string        // overrides wss://server/websocket when set
	profileRefresh time.Duration // 0 = never re-read the profile
	staleAfter     time.Duration // 0 = silence is never treated as offline
	silenceReport  time.Duration // how often the longest silence is logged
	refreshNow     chan struct{}
	seenUnhandled  map[byte]bool // commands already logged as unhandled (Listen goroutine only)

	mu              sync.RWMutex
	profile         *Profile
	devices         map[int]*DeviceState
	callbacks       []func(DeviceUpdate)
	statusCallbacks []func(StatusChange)
	refreshPending  bool
	refreshID       uint16
	refreshMisses   int
	profileGen      int  // profiles loaded, at connect or by re-read
	bareTarget      bool // the cloud addresses HARDWARE with "dashId", not "dashId-deviceId"
	writes          map[uint16]*pendingWrite
}

// DeviceState holds the current state of a CoolBot device.
//
// Two different things are called "status" and they must not share a field:
// CloudStatus is the cloud's view of the connection ("ONLINE"), StatusWord
// is the controller's own pin 2 ("OK", "Hot", …). Sharing one field let
// every pin-2 update overwrite "ONLINE", and the publisher then reported the
// controller offline forever (KB-1163).
type DeviceState struct {
	ID     int
	DashID int
	Name   string
	Token  string
	// CloudStatus is the cloud's latest word on the controller's connection:
	// from the profile at connect, then kept current during the session by
	// the cloud's notices, profile re-reads and HARDWARE messages. Empty
	// while the exporter itself is disconnected. Use Online(), which also
	// accounts for Stale.
	CloudStatus string
	// Stale is set when the controller has sent nothing for longer than the
	// staleness limit; only a HARDWARE message clears it.
	Stale bool
	// OfflineReason is why Online() is false, when a transition made it so.
	OfflineReason string
	// LastHardware is when the last HARDWARE message arrived, or the time
	// of connect when none has.
	LastHardware time.Time
	StatusWord   string
	RoomTemp     float64
	FrostTemp    float64
	SetPoint     float64
	TooHotTemp   float64
	TooColdTemp  float64
	HeaterOn     int
	PowerOn      int
	// The alarm pins, raw: the controller writes 255 for raised. Consumers
	// treat > 0 as raised, as the vendor's alert rules do.
	AlarmHot        int
	AlarmCold       int
	RoomSensorError int
	FinsSensorError int
	HeaterError     int
	RSSI            int
	FirmwareVersion string
	// Pins holds the raw value of every pin received since connect, or since
	// the controller last came back online (going offline empties it), by
	// pin number. A pin absent here has not been heard from: the profile's pin
	// storage omits the live readings (room, fins, status), so at connect
	// the typed fields above read zero for them, and publishing that zero
	// would put a 0 °F room on the dashboard (KB-1163).
	Pins map[int]string
	// PinSeen says, for each entry of Pins, when it arrived and whether the
	// controller sent it (a HARDWARE message) or it is the cloud's stored
	// value from the profile.
	PinSeen    map[int]PinSeen
	LastUpdate time.Time

	offlineSince  time.Time
	maxSilence    time.Duration // longest gap between HARDWARE messages since the last report
	hardwareCount int           // HARDWARE messages since the last report
}

// PinSeen is where and when a pin value came from.
type PinSeen struct {
	At             time.Time
	FromController bool
}

// copy returns the state with its own Pins maps, so a caller reading it
// outside the lock does not race the listener writing the original.
func (d *DeviceState) copy() DeviceState {
	out := *d
	out.Pins = make(map[int]string, len(d.Pins))
	for pin, v := range d.Pins {
		out.Pins[pin] = v
	}
	out.PinSeen = make(map[int]PinSeen, len(d.PinSeen))
	for pin, v := range d.PinSeen {
		out.PinSeen[pin] = v
	}
	return out
}

// DeviceUpdate is sent when device state changes.
type DeviceUpdate struct {
	DeviceID  int
	Pin       int
	PinName   string
	Value     string
	Timestamp time.Time
}

// Profile contains the user profile data from the server.
type Profile struct {
	Dashboards   []Dashboard     `json:"dashBoards"`
	Subscription json.RawMessage `json:"subscription,omitempty"`
	Account      json.RawMessage `json:"account,omitempty"`
}

type Dashboard struct {
	ID          int               `json:"id"`
	Name        string            `json:"name"`
	Devices     []Device          `json:"devices"`
	Widgets     []Widget          `json:"widgets"`
	PinsStorage map[string]string `json:"pinsStorage"`
}

type Device struct {
	ID             int          `json:"id"`
	Name           string       `json:"name"`
	BoardType      string       `json:"boardType"`
	Token          string       `json:"token"`
	Status         string       `json:"status"`
	ConnectionType string       `json:"connectionType"`
	ConnectTime    int64        `json:"connectTime"`
	DisconnectTime int64        `json:"disconnectTime"`
	LastLoggedIP   string       `json:"lastLoggedIP"`
	HardwareInfo   HardwareInfo `json:"hardwareInfo"`
}

type HardwareInfo struct {
	Version           string `json:"version"`
	BoardType         string `json:"boardType"`
	Build             string `json:"build"`
	HeartbeatInterval int    `json:"heartbeatInterval"`
}

type Widget struct {
	Type      string  `json:"type"`
	ID        int     `json:"id"`
	Label     string  `json:"label"`
	DeviceID  int     `json:"deviceId"`
	PinType   string  `json:"pinType"`
	Pin       int     `json:"pin"`
	Min       float64 `json:"min"`
	Max       float64 `json:"max"`
	Value     string  `json:"value"`
	Frequency int     `json:"frequency"`
}

type Subscription struct {
	Plan   string `json:"plan"`
	Status string `json:"status"`
}

type Account struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

// New creates a new CoolBot client.
func New(email, password string, opts ...Option) *Client {
	c := &Client{
		server:      DefaultServer,
		credentials: protocol.NewCredentials(email, password),
		logger:      slog.Default(),
		devices:     make(map[int]*DeviceState),

		profileRefresh: DefaultProfileRefresh,
		silenceReport:  time.Hour,
		refreshNow:     make(chan struct{}, 1),
		seenUnhandled:  make(map[byte]bool),
		writes:         make(map[uint16]*pendingWrite),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Option configures a Client.
type Option func(*Client)

// WithServer sets a custom server address.
func WithServer(server string) Option {
	return func(c *Client) {
		c.server = server
	}
}

// WithLogger sets a custom logger.
func WithLogger(logger *slog.Logger) Option {
	return func(c *Client) {
		c.logger = logger
	}
}

// OnUpdate registers a callback for device updates.
func (c *Client) OnUpdate(fn func(DeviceUpdate)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.callbacks = append(c.callbacks, fn)
}

// Connect establishes a connection and authenticates.
func (c *Client) Connect(ctx context.Context) error {
	url := c.url
	if url == "" {
		url = fmt.Sprintf("wss://%s%s", c.server, DefaultWSPath)
	}
	c.logger.Info("connecting", "url", url)

	opts := &websocket.DialOptions{
		HTTPHeader: map[string][]string{
			"Origin": {"https://cb.storeitcold.com"},
		},
	}

	conn, _, err := websocket.Dial(ctx, url, opts)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	c.connMu.Lock()
	c.conn = conn
	c.connMu.Unlock()

	// Send LOGIN
	if err := c.login(ctx); err != nil {
		conn.Close(websocket.StatusInternalError, "login failed")
		return err
	}

	// Load profile
	if err := c.loadProfile(ctx); err != nil {
		conn.Close(websocket.StatusInternalError, "load profile failed")
		return err
	}

	c.connected.Store(true)
	c.logger.Info("connected", "email", c.credentials.Email)
	return nil
}

// Connected reports whether the client has a session with the cloud. It
// says nothing about the controller: see DeviceState.Online.
func (c *Client) Connected() bool {
	return c.connected.Load()
}

// Close closes the connection.
func (c *Client) Close() error {
	c.connected.Store(false)
	if conn := c.connection(); conn != nil {
		return conn.Close(websocket.StatusNormalClosure, "")
	}
	return nil
}

func (c *Client) connection() *websocket.Conn {
	c.connMu.Lock()
	defer c.connMu.Unlock()
	return c.conn
}

func (c *Client) nextMsgID() uint16 {
	return uint16(c.msgID.Add(1))
}

func (c *Client) sendBinary(ctx context.Context, data []byte) error {
	// Header only: the body of a LOGIN is the email and the password hash.
	c.logger.Debug("sending", "cmd", protocol.CommandName(data[0]), "hex", hex.EncodeToString(data[:min(len(data), protocol.HeaderSize)]))
	conn := c.connection()
	if conn == nil {
		return fmt.Errorf("not connected")
	}
	return conn.Write(ctx, websocket.MessageBinary, data)
}

func (c *Client) receiveBinary(ctx context.Context) (*protocol.Message, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ReadTimeout)
	defer cancel()

	_, data, err := c.connection().Read(ctx)
	if err != nil {
		return nil, nil, err
	}

	msg, err := protocol.ParseMessage(data)
	if err != nil {
		return nil, data, err
	}

	c.logger.Debug("received", "cmd", protocol.CommandName(msg.Command), "msgID", msg.MessageID, "len", msg.Length)
	return msg, data, nil
}

func (c *Client) login(ctx context.Context) error {
	msgID := c.nextMsgID()
	params := c.credentials.LoginParams()
	msg := protocol.FormatMessage(protocol.CmdLogin, msgID, params...)

	c.logger.Debug("login", "params", params[0]) // Log email only

	if err := c.sendBinary(ctx, msg); err != nil {
		return fmt.Errorf("send login: %w", err)
	}

	resp, _, err := c.receiveBinary(ctx)
	if err != nil {
		return fmt.Errorf("receive login response: %w", err)
	}

	if !resp.IsOK() {
		return fmt.Errorf("login failed: status=%d", resp.Status())
	}

	c.logger.Debug("login successful")
	return nil
}

func (c *Client) loadProfile(ctx context.Context) error {
	msgID := c.nextMsgID()
	msg := protocol.FormatMessage(protocol.CmdLoadProfileGZ, msgID)

	if err := c.sendBinary(ctx, msg); err != nil {
		return fmt.Errorf("send load profile: %w", err)
	}

	// Wait for LOAD_PROFILE response, skip other messages (like HARDWARE updates)
	var profileData []byte
	for i := 0; i < 10; i++ { // Max 10 attempts to find profile response
		resp, data, err := c.receiveBinary(ctx)
		if err != nil {
			return fmt.Errorf("receive profile: %w", err)
		}

		// Skip hardware updates and other messages
		if resp.Command == protocol.CmdHardware {
			c.logger.Debug("skipping hardware message while loading profile")
			continue
		}

		// Check for profile response
		if resp.Command == protocol.CmdLoadProfileGZ {
			// Log first bytes to debug format
			if len(data) > protocol.HeaderSize {
				preview := data[protocol.HeaderSize:min(len(data), protocol.HeaderSize+20)]
				c.logger.Debug("profile data received", "len", len(data)-protocol.HeaderSize, "first_bytes", fmt.Sprintf("%x", preview))
			}
			profileData = data[protocol.HeaderSize:]
			break
		}
	}

	if len(profileData) == 0 {
		return fmt.Errorf("no profile data received")
	}

	profile, err := c.parseProfile(profileData)
	if err != nil {
		return fmt.Errorf("parse profile: %w", err)
	}

	c.mu.Lock()
	c.profile = profile
	c.initDeviceStates()
	c.refreshPending = false
	c.refreshMisses = 0
	c.profileGen++
	c.mu.Unlock()

	c.logger.Info("profile loaded", "dashboards", len(profile.Dashboards))
	return nil
}

func (c *Client) parseProfile(data []byte) (*Profile, error) {
	// Check for zlib magic bytes (0x78 0x9c, 0x78 0x01, 0x78 0x5e, 0x78 0xda)
	if len(data) >= 2 && data[0] == 0x78 {
		reader, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("zlib reader: %w", err)
		}
		defer reader.Close()

		decompressed, err := io.ReadAll(reader)
		if err != nil {
			return nil, fmt.Errorf("zlib read: %w", err)
		}
		data = decompressed
		c.logger.Debug("decompressed profile", "size", len(data))
	}

	// Find JSON start
	jsonStart := bytes.IndexByte(data, '{')
	if jsonStart >= 0 {
		data = data[jsonStart:]
	}

	var profile Profile
	if err := json.Unmarshal(data, &profile); err != nil {
		// Log first 100 chars for debugging
		preview := string(data[:min(len(data), 100)])
		return nil, fmt.Errorf("json unmarshal: %w (preview: %s)", err, preview)
	}
	return &profile, nil
}

func (c *Client) initDeviceStates() {
	for _, dash := range c.profile.Dashboards {
		for _, dev := range dash.Devices {
			now := time.Now()
			state := &DeviceState{
				ID:           dev.ID,
				DashID:       dash.ID,
				Name:         dev.Name,
				Token:        dev.Token,
				CloudStatus:  dev.Status,
				LastUpdate:   now,
				LastHardware: now,
				offlineSince: now,
			}

			// Initialize from pinsStorage
			for key, val := range dash.PinsStorage {
				var devID, pin int
				if _, err := fmt.Sscanf(key, "%d-v%d", &devID, &pin); err != nil {
					continue
				}
				if devID == dev.ID {
					c.applyPinValue(state, pin, val, false)
				}
			}

			c.devices[dev.ID] = state
		}
	}
}

// applyPinValue records a pin value. fromController is true for a HARDWARE
// message and false for the cloud's stored value from a profile.
func (c *Client) applyPinValue(state *DeviceState, pin int, value string, fromController bool) {
	if state.Pins == nil {
		state.Pins = make(map[int]string)
	}
	if state.PinSeen == nil {
		state.PinSeen = make(map[int]PinSeen)
	}
	state.Pins[pin] = value
	state.PinSeen[pin] = PinSeen{At: time.Now(), FromController: fromController}
	switch pin {
	case protocol.PinRoomTemp:
		state.RoomTemp, _ = strconv.ParseFloat(value, 64)
	case protocol.PinFinsTemp:
		state.FrostTemp, _ = strconv.ParseFloat(value, 64)
	case protocol.PinSetPoint:
		state.SetPoint, _ = strconv.ParseFloat(value, 64)
	case protocol.PinTooHotTemp:
		state.TooHotTemp, _ = strconv.ParseFloat(value, 64)
	case protocol.PinTooColdTemp:
		state.TooColdTemp, _ = strconv.ParseFloat(value, 64)
	case protocol.PinHeaterOn:
		state.HeaterOn, _ = strconv.Atoi(value)
	case protocol.PinPowerOn:
		state.PowerOn, _ = strconv.Atoi(value)
	case protocol.PinAlarmHot:
		state.AlarmHot, _ = strconv.Atoi(value)
	case protocol.PinAlarmCold:
		state.AlarmCold, _ = strconv.Atoi(value)
	case protocol.PinRoomSensorError:
		state.RoomSensorError, _ = strconv.Atoi(value)
	case protocol.PinFinsSensorError:
		state.FinsSensorError, _ = strconv.Atoi(value)
	case protocol.PinHeaterError:
		state.HeaterError, _ = strconv.Atoi(value)
	case protocol.PinRSSI:
		state.RSSI, _ = strconv.Atoi(value)
	case protocol.PinFirmwareVersion:
		state.FirmwareVersion = value
	case protocol.PinStatus:
		state.StatusWord = value
	}
	state.LastUpdate = time.Now()
}

// Listen processes incoming messages until the context is cancelled or the
// connection fails.
//
// The server is quiet between pin updates, and a quiet ReadTimeout is not a
// dead connection: on a read deadline the client sends a PING (the Blynk
// keepalive the server expects from a client anyway) and keeps listening. Only
// a read error that is not the deadline — the server closed the socket, the
// network went away — ends the loop, and the caller reconnects.
func (c *Client) Listen(ctx context.Context) error {
	// No per-read deadline here: the websocket library closes the
	// connection when a Read's context expires, so a quiet 30 s would kill
	// the session. Reads block on the parent context; a keepalive goroutine
	// sends the Blynk PING the server expects, and the server's own PINGs
	// are answered in handleMessage.
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// A helper that fails ends the session: it records why and cancels the
	// context, which is what unblocks the read below.
	var (
		failOnce sync.Once
		failErr  error
	)
	fail := func(err error) {
		failOnce.Do(func() {
			failErr = err
			cancel()
		})
	}

	go func() {
		t := time.NewTicker(HeartbeatTimeout)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := c.ping(ctx); err != nil {
					fail(fmt.Errorf("keepalive: %w", err))
					return
				}
			}
		}
	}()

	// Re-read the cloud's view of each controller. The request goes out
	// here; the answer is handled by the read loop like any other message.
	if c.profileRefresh > 0 {
		go func() {
			t := time.NewTicker(c.profileRefresh)
			defer t.Stop()
			for {
				scheduled := false
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					scheduled = true
				case <-c.refreshNow:
				}
				if err := c.requestProfile(ctx, scheduled); err != nil {
					fail(err)
					return
				}
			}
		}()
	}

	// Watch for silence, and report the longest one seen.
	go func() {
		check := time.NewTicker(c.silenceCheckEvery())
		defer check.Stop()
		report := time.NewTicker(c.silenceReport)
		defer report.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-check.C:
				c.checkSilence(now)
			case now := <-report.C:
				c.reportSilence(now)
			}
		}
	}()

	for {
		_, data, err := c.connection().Read(ctx)
		if err != nil {
			if parent.Err() != nil {
				return parent.Err()
			}
			if ctx.Err() != nil && failErr != nil {
				return failErr
			}
			return fmt.Errorf("receive: %w", err)
		}
		msg, err := protocol.ParseMessage(data)
		if err != nil {
			c.logger.Debug("unparseable message", "error", err, "len", len(data))
			continue
		}
		c.logger.Debug("received", "cmd", protocol.CommandName(msg.Command), "msgID", msg.MessageID, "len", msg.Length)
		c.handleMessage(msg)
	}
}

// ping sends the Blynk keepalive.
func (c *Client) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, HeartbeatTimeout)
	defer cancel()
	return c.sendBinary(ctx, protocol.FormatMessage(protocol.CmdPing, c.nextMsgID()))
}

// MarkDisconnected clears every device's cloud status so a publisher
// reports it offline rather than republishing the last readings as if they
// were live.
func (c *Client) MarkDisconnected() {
	var changes []*StatusChange
	c.mu.Lock()
	for _, state := range c.devices {
		changes = append(changes, c.transition(state, ReasonDisconnected, func() {
			state.CloudStatus = ""
		}))
	}
	c.mu.Unlock()
	c.dispatch(changes)
}

func (c *Client) handleMessage(msg *protocol.Message) {
	switch msg.Command {
	case protocol.CmdHardware:
		c.handleHardware(msg)
	case protocol.CmdPing:
		// Send pong response
		pong := protocol.FormatResponse(msg.MessageID, protocol.StatusOK)
		c.sendBinary(context.Background(), pong)
	case protocol.CmdDeviceOffline:
		c.handleDeviceOffline(msg)
	case protocol.CmdHardwareConnected:
		c.handleHardwareConnected(msg)
	case protocol.CmdLoadProfileGZ:
		c.handleProfileRefresh(msg)
	case protocol.CmdResponse:
		c.handleResponse(msg)
	default:
		// Said once per command, at info: what this cloud sends beyond the
		// documented messages is only learnt by watching it. The body is
		// not logged.
		if !c.seenUnhandled[msg.Command] {
			c.seenUnhandled[msg.Command] = true
			c.logger.Info("unhandled command from cloud (logged once)", "cmd", protocol.CommandName(msg.Command),
				"code", msg.Command, "msgID", msg.MessageID, "len", len(msg.Body))
		}
	}
}

// handleResponse looks at the two responses that say something about a
// controller; the rest are answers to keepalive PINGs.
func (c *Client) handleResponse(msg *protocol.Message) {
	c.mu.RLock()
	refused := c.refreshPending && msg.MessageID == c.refreshID && msg.Status() != protocol.StatusOK
	write := c.writes[msg.MessageID]
	c.mu.RUnlock()
	switch {
	case write != nil:
		// The cloud's answer to a pin write we sent.
		select {
		case write.response <- msg.Status():
		default:
		}
	case refused:
		// Left pending: the next tick counts it as a miss.
		c.logger.Warn("profile refresh refused", "status", msg.Status())
	case msg.Status() == protocol.StatusDeviceWentOffline:
		// Older Blynk servers announce an offline device this way, without
		// naming it. Ask the cloud which one rather than guess.
		c.logger.Info("cloud response: a device went offline; re-reading profile", "msgID", msg.MessageID)
		c.refreshSoon()
	}
}

func (c *Client) handleHardware(msg *protocol.Message) {
	// Format: [dashboardId or dashboardId-deviceId, "vw", pin, value]
	if len(msg.Params) < 4 {
		return
	}

	if msg.Params[1] != "vw" {
		return
	}

	pin, err := strconv.Atoi(msg.Params[2])
	if err != nil {
		return
	}
	value := msg.Params[3]
	now := time.Now()

	var changes []*StatusChange
	deviceID := 0
	c.mu.Lock()
	// A pin write comes from the controller, so it is proof of life: it
	// brings the device back online whatever took it offline.
	states, exact := c.targets(msg.Params[0])
	_, _, hasDevice := parseTarget(msg.Params[0])
	c.bareTarget = !hasDevice
	for _, state := range states {
		if exact {
			deviceID = state.ID
		}
		if state.Online() {
			if gap := now.Sub(state.LastHardware); gap > state.maxSilence {
				state.maxSilence = gap
			}
		}
		changes = append(changes, c.transition(state, ReasonHardware, func() {
			state.CloudStatus = "ONLINE"
			state.Stale = false
		}))
		state.LastHardware = now
		state.hardwareCount++
		c.applyPinValue(state, pin, value, true)
		for _, w := range c.writes {
			if w.deviceID == state.ID && w.pin == pin {
				select {
				case w.echo <- value:
				default:
				}
			}
		}
	}
	callbacks := append([]func(DeviceUpdate){}, c.callbacks...)
	c.mu.Unlock()

	// The transition goes out first, so a subscriber sees "online" before
	// the reading that proved it. Callbacks run outside the lock.
	c.dispatch(changes)
	for _, ch := range changes {
		if ch != nil {
			// Back from offline: fetch the cloud's stored pin values too.
			c.refreshSoon()
			break
		}
	}

	update := DeviceUpdate{
		DeviceID:  deviceID,
		Pin:       pin,
		PinName:   protocol.PinName(pin),
		Value:     value,
		Timestamp: now,
	}
	for _, cb := range callbacks {
		cb(update)
	}
}

// GetDevices returns a copy of all device states.
func (c *Client) GetDevices() []DeviceState {
	c.mu.RLock()
	defer c.mu.RUnlock()

	devices := make([]DeviceState, 0, len(c.devices))
	for _, d := range c.devices {
		devices = append(devices, d.copy())
	}
	return devices
}

// GetDevice returns a copy of a device state by ID.
func (c *Client) GetDevice(id int) (DeviceState, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if d, ok := c.devices[id]; ok {
		return d.copy(), true
	}
	return DeviceState{}, false
}
