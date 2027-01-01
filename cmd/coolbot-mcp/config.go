package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Config is everything the server reads from the environment, except the
// CoolBot credentials, which go straight to the client and are never kept
// here.
type Config struct {
	ReadOnly     bool // COOLBOT_MCP_READONLY: no write tool at all
	AllowDisable bool // COOLBOT_MCP_ALLOW_DISABLE: offer coolbot_disable (power off, alerts off)

	SetPointMin     float64 // COOLBOT_MCP_SET_POINT_MIN, °F
	SetPointMax     float64 // COOLBOT_MCP_SET_POINT_MAX, °F
	SetPointMaxStep float64 // COOLBOT_MCP_SET_POINT_MAX_STEP: largest change in one write, °F
	TooHotMax       float64 // COOLBOT_MCP_TOO_HOT_MAX, °F
	TooColdMin      float64 // COOLBOT_MCP_TOO_COLD_MIN, °F
	AlarmGapMin     float64 // COOLBOT_MCP_ALARM_GAP_MIN: least distance between set point and either threshold, °F

	ConfirmTimeout time.Duration // COOLBOT_MCP_CONFIRM_TIMEOUT: how long to wait for the controller's read-back
	AuditFile      string        // COOLBOT_MCP_AUDIT_FILE: append-only audit log, optional

	ProfileRefresh time.Duration // COOLBOT_MCP_PROFILE_REFRESH
	StaleAfter     time.Duration // COOLBOT_MCP_STALE_AFTER
}

// DefaultConfig is the conservative set of limits: a walk-in cooler holding
// flowers, where a wrong set point costs a crop.
func DefaultConfig() Config {
	return Config{
		SetPointMin:     33,
		SetPointMax:     50,
		SetPointMaxStep: 5,
		TooHotMax:       55,
		TooColdMin:      30,
		AlarmGapMin:     1,
		ConfirmTimeout:  45 * time.Second,
		ProfileRefresh:  60 * time.Second,
	}
}

// LoadConfig reads the configuration through getenv. A value that does not
// parse, or limits that contradict each other, are an error: the server
// must not start with guard rails it did not understand.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := DefaultConfig()
	var errs []string

	boolVar := func(key string, dst *bool) {
		v := strings.TrimSpace(getenv(key))
		if v == "" {
			return
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s=%q is not true or false", key, v))
			return
		}
		*dst = b
	}
	floatVar := func(key string, dst *float64) {
		v := strings.TrimSpace(getenv(key))
		if v == "" {
			return
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			errs = append(errs, fmt.Sprintf("%s=%q is not a number", key, v))
			return
		}
		*dst = f
	}
	durVar := func(key string, dst *time.Duration) {
		v := strings.TrimSpace(getenv(key))
		if v == "" {
			return
		}
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			errs = append(errs, fmt.Sprintf("%s=%q is not a duration such as 45s", key, v))
			return
		}
		*dst = d
	}

	boolVar("COOLBOT_MCP_READONLY", &cfg.ReadOnly)
	boolVar("COOLBOT_MCP_ALLOW_DISABLE", &cfg.AllowDisable)
	floatVar("COOLBOT_MCP_SET_POINT_MIN", &cfg.SetPointMin)
	floatVar("COOLBOT_MCP_SET_POINT_MAX", &cfg.SetPointMax)
	floatVar("COOLBOT_MCP_SET_POINT_MAX_STEP", &cfg.SetPointMaxStep)
	floatVar("COOLBOT_MCP_TOO_HOT_MAX", &cfg.TooHotMax)
	floatVar("COOLBOT_MCP_TOO_COLD_MIN", &cfg.TooColdMin)
	floatVar("COOLBOT_MCP_ALARM_GAP_MIN", &cfg.AlarmGapMin)
	durVar("COOLBOT_MCP_CONFIRM_TIMEOUT", &cfg.ConfirmTimeout)
	durVar("COOLBOT_MCP_PROFILE_REFRESH", &cfg.ProfileRefresh)
	durVar("COOLBOT_MCP_STALE_AFTER", &cfg.StaleAfter)
	cfg.AuditFile = strings.TrimSpace(getenv("COOLBOT_MCP_AUDIT_FILE"))

	if cfg.SetPointMin >= cfg.SetPointMax {
		errs = append(errs, "COOLBOT_MCP_SET_POINT_MIN must be below COOLBOT_MCP_SET_POINT_MAX")
	}
	// Water freezes at 32 °F and nothing a CoolBot room holds wants 80 °F:
	// limits outside this are a typo, not a choice.
	if cfg.SetPointMin < 32 || cfg.SetPointMax > 80 {
		errs = append(errs, "set point limits must lie within 32-80 °F")
	}
	if cfg.SetPointMaxStep <= 0 {
		errs = append(errs, "COOLBOT_MCP_SET_POINT_MAX_STEP must be above 0")
	}
	if cfg.AlarmGapMin <= 0 {
		errs = append(errs, "COOLBOT_MCP_ALARM_GAP_MIN must be above 0")
	}
	if cfg.TooHotMax <= cfg.SetPointMin || cfg.TooColdMin >= cfg.SetPointMax {
		errs = append(errs, "alarm threshold limits leave no room around the set point range")
	}
	if cfg.ConfirmTimeout < time.Second {
		errs = append(errs, "COOLBOT_MCP_CONFIRM_TIMEOUT must be at least 1s")
	}
	if len(errs) > 0 {
		return cfg, fmt.Errorf("configuration: %s", strings.Join(errs, "; "))
	}
	return cfg, nil
}
