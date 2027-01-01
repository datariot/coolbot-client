package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// AuditEntry is one line of the write audit: every call to a write tool,
// whether it previewed, was refused, or reached the controller. It holds no
// credential and no device token.
type AuditEntry struct {
	Time     string `json:"time"`
	Tool     string `json:"tool"`
	Action   string `json:"action"`
	DeviceID *int   `json:"device_id,omitempty"`
	Device   string `json:"device,omitempty"`
	Setting  string `json:"setting,omitempty"`
	Pin      *int   `json:"pin,omitempty"`
	Old      string `json:"old,omitempty"`
	New      string `json:"new,omitempty"`
	Reason   string `json:"reason"`
	// Outcome: preview, refused (by this server, nothing sent), confirmed,
	// unconfirmed, cloud_refused, not_sent.
	Outcome   string `json:"outcome"`
	Sent      bool   `json:"sent"`
	Confirmed bool   `json:"confirmed"`
	Detail    string `json:"detail,omitempty"`
}

// auditLog appends entries to the process log and, when a path is set, to
// a file opened append-only.
type auditLog struct {
	mu     sync.Mutex
	logger *slog.Logger
	path   string
	now    func() time.Time
}

func newAuditLog(logger *slog.Logger, path string) *auditLog {
	return &auditLog{logger: logger, path: path, now: time.Now}
}

// check makes sure an entry could be written. A write is refused when its
// audit line would be lost.
func (a *auditLog) check() error {
	if a.path == "" {
		return nil
	}
	f, err := os.OpenFile(a.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("audit file not writable: %w", err)
	}
	return f.Close()
}

// record writes one entry. The error matters only before a write is sent;
// afterwards the log line is what remains.
func (a *auditLog) record(e AuditEntry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	e.Time = a.now().UTC().Format(time.RFC3339)
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	a.logger.Info("audit", "entry", string(line))
	if a.path == "" {
		return nil
	}
	f, err := os.OpenFile(a.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		a.logger.Error("audit file not writable", "error", err)
		return fmt.Errorf("audit file not writable: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		a.logger.Error("audit file write failed", "error", err)
		return fmt.Errorf("audit file write: %w", err)
	}
	return nil
}
