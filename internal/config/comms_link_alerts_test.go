package config

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommsLinkAlerts_DefaultsUnset(t *testing.T) {
	c := setupTestConfigFromYAML(t, "comms:\n  enable: true\n")
	assert.True(t, c.GetCommsLinkAlertsNoPeersBlock())
	assert.True(t, c.GetCommsLinkAlertsRestoredTone())
	assert.Equal(t, 180*time.Second, c.GetCommsLinkAlertsRestoredAfter())
	assert.Equal(t, 10*time.Second, c.GetCommsLinkAlertsPeerTimeout())
}

func TestCommsLinkAlerts_ExplicitFalse(t *testing.T) {
	c := setupTestConfigFromYAML(t, "comms:\n  linkAlerts:\n    noPeersBlock: false\n    restoredTone: false\n")
	assert.False(t, c.GetCommsLinkAlertsNoPeersBlock())
	assert.False(t, c.GetCommsLinkAlertsRestoredTone())
}

func TestCommsLinkAlerts_LoadAndClamp(t *testing.T) {
	tests := []struct {
		name      string
		after     int
		peer      int
		wantAfter time.Duration
		wantPeer  time.Duration
	}{
		{"in range", 300, 15, 300 * time.Second, 15 * time.Second},
		{"zero clamps up", 0, 0, 30 * time.Second, 8 * time.Second},
		{"one below min", 29, 7, 30 * time.Second, 8 * time.Second},
		{"at min", 30, 8, 30 * time.Second, 8 * time.Second},
		{"at max", 3600, 60, 3600 * time.Second, 60 * time.Second},
		{"one above max", 3601, 61, 3600 * time.Second, 60 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, fmt.Sprintf(
				"comms:\n  linkAlerts:\n    restoredAfterSeconds: %d\n    peerTimeoutSeconds: %d\n", tt.after, tt.peer))
			assert.Equal(t, tt.wantAfter, c.GetCommsLinkAlertsRestoredAfter())
			assert.Equal(t, tt.wantPeer, c.GetCommsLinkAlertsPeerTimeout())
		})
	}
}

// TestCommsLinkAlerts_HugeValuesClampToMax pins that the integer seconds are
// clamped before the conversion to time.Duration: 9999999999999 s overflows
// int64 nanoseconds and would otherwise wrap to an arbitrary value first.
func TestCommsLinkAlerts_HugeValuesClampToMax(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{"overflows Duration", "9999999999999"},
		{"wraps Duration negative", "9223372037"},
		{"above MaxInt64", "18446744073709551615"},
		{"beyond uint64", "99999999999999999999"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, fmt.Sprintf(
				"comms:\n  linkAlerts:\n    restoredAfterSeconds: %[1]s\n    peerTimeoutSeconds: %[1]s\n", tt.value))
			assert.Equal(t, 3600*time.Second, c.GetCommsLinkAlertsRestoredAfter())
			assert.Equal(t, 60*time.Second, c.GetCommsLinkAlertsPeerTimeout())
		})
	}
}

// TestCommsLinkAlerts_NonNumericUsesDefault pins that a value which is not a
// number falls back to the default, not to the clamp floor.
func TestCommsLinkAlerts_NonNumericUsesDefault(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{"duration string", `"10s"`},
		{"word", "abc"},
		{"empty string", `""`},
		{"boolean", "true"},
		{"list", "[1, 2]"},
		{"NaN", ".nan"},
	}
	for _, tt := range tests {
		t.Run("restoredAfterSeconds "+tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, "comms:\n  linkAlerts:\n    restoredAfterSeconds: "+tt.value+"\n")
			assert.Equal(t, 180*time.Second, c.GetCommsLinkAlertsRestoredAfter())
		})
		t.Run("peerTimeoutSeconds "+tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, "comms:\n  linkAlerts:\n    peerTimeoutSeconds: "+tt.value+"\n")
			assert.Equal(t, 10*time.Second, c.GetCommsLinkAlertsPeerTimeout())
		})
	}
}

// TestCommsLinkAlerts_QuotedNumberIsNumeric pins that a quoted integer still
// counts as a number and is clamped like an unquoted one.
func TestCommsLinkAlerts_QuotedNumberIsNumeric(t *testing.T) {
	c := setupTestConfigFromYAML(t,
		"comms:\n  linkAlerts:\n    restoredAfterSeconds: \"300\"\n    peerTimeoutSeconds: \"2\"\n")
	assert.Equal(t, 300*time.Second, c.GetCommsLinkAlertsRestoredAfter())
	assert.Equal(t, 8*time.Second, c.GetCommsLinkAlertsPeerTimeout())
}

// TestCommsLinkAlerts_QuotedStringsParseAsDecimal pins that one parser both
// decides whether a quoted value is a number and reads it: a hex string is not
// a number here (it must not land on the clamp floor), and a leading zero does
// not make a value octal.
func TestCommsLinkAlerts_QuotedStringsParseAsDecimal(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		wantAfter time.Duration
		wantPeer  time.Duration
	}{
		{name: "hex is not a number", value: `"0x12C"`, wantAfter: 180 * time.Second, wantPeer: 10 * time.Second},
		{name: "leading zero is decimal ten", value: `"010"`, wantAfter: 30 * time.Second, wantPeer: 10 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, fmt.Sprintf(
				"comms:\n  linkAlerts:\n    restoredAfterSeconds: %[1]s\n    peerTimeoutSeconds: %[1]s\n", tt.value))
			assert.Equal(t, tt.wantAfter, c.GetCommsLinkAlertsRestoredAfter())
			assert.Equal(t, tt.wantPeer, c.GetCommsLinkAlertsPeerTimeout())
		})
	}
}

func TestPersistCommsLinkAlerts_RoundTripPreservesComments(t *testing.T) {
	c := setupTestConfigFromYAML(t, "# keep me\ncomms:\n  enable: true # inline\n")
	off, after := false, 300*time.Second
	require.NoError(t, c.PersistCommsLinkAlerts(&off, nil, &after))
	assert.False(t, c.GetCommsLinkAlertsNoPeersBlock())
	assert.True(t, c.GetCommsLinkAlertsRestoredTone(), "nil field must stay at its default")
	assert.Equal(t, 300*time.Second, c.GetCommsLinkAlertsRestoredAfter())
	raw, err := os.ReadFile(c.v.ConfigFileUsed())
	require.NoError(t, err)
	assert.Contains(t, string(raw), "# keep me")
	assert.Contains(t, string(raw), "# inline")
	assert.Contains(t, string(raw), "noPeersBlock: false\n")
	assert.Contains(t, string(raw), "restoredAfterSeconds: 300\n")
	assert.NotContains(t, string(raw), "restoredTone")

	// A fresh viper re-parses the file from disk, so the assertions do not
	// rest on the in-memory values Persist set.
	v := viper.New()
	v.SetConfigFile(c.v.ConfigFileUsed())
	require.NoError(t, v.ReadInConfig())

	reread := NewWithoutWatch(v)
	assert.False(t, reread.GetCommsLinkAlertsNoPeersBlock())
	assert.True(t, reread.GetCommsLinkAlertsRestoredTone())
	assert.Equal(t, 300*time.Second, reread.GetCommsLinkAlertsRestoredAfter())
	assert.Equal(t, 10*time.Second, reread.GetCommsLinkAlertsPeerTimeout())
}

func TestPersistCommsLinkAlerts_NoConfigFile(t *testing.T) {
	c := NewWithoutWatch(viper.New())
	on := true
	assert.Error(t, c.PersistCommsLinkAlerts(&on, nil, nil))
}

func TestPersistCommsLinkAlerts_NormalizesRestoredAfter(t *testing.T) {
	tests := []struct {
		name    string
		in      time.Duration
		wantSec int
	}{
		{"below min", 5 * time.Second, 30},
		{"above max", 10000 * time.Second, 3600},
		{"rounds up", 29600 * time.Millisecond, 30},
		{"rounds down", 30400 * time.Millisecond, 30},
		{"rounds up in range", 45600 * time.Millisecond, 46},
		{"sub-second", 500 * time.Millisecond, 30},
		{"negative", -10 * time.Second, 30},
		{"in range", 300 * time.Second, 300},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, "comms:\n  enable: true\n")
			require.NoError(t, c.PersistCommsLinkAlerts(nil, nil, &tt.in))
			raw, err := os.ReadFile(c.v.ConfigFileUsed())
			require.NoError(t, err)
			assert.Contains(t, string(raw), fmt.Sprintf("restoredAfterSeconds: %d\n", tt.wantSec))
			assert.Equal(t, time.Duration(tt.wantSec)*time.Second, c.GetCommsLinkAlertsRestoredAfter())
		})
	}
}
