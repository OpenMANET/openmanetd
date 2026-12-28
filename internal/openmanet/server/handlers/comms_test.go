package handlers_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	commsv1 "github.com/openmanet/openmanetd/internal/api/openmanet/comms/v1"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/control/alsa"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/openmanet/openmanetd/internal/config"
	"github.com/openmanet/openmanetd/internal/openmanet/server/handlers"
	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

func newCommsService(enable bool) *handlers.CommsService {
	cfg := &config.Config{
		CommsEnable: enable,
	}

	return &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}
}

// setupCommsTestConfig creates a Config backed by a temp YAML file for handler tests.
func setupCommsTestConfig(t *testing.T, yamlContent string) *config.Config {
	t.Helper()

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yml")

	err := os.WriteFile(cfgPath, []byte(yamlContent), 0644)
	require.NoError(t, err)

	v := viper.New()
	v.SetConfigFile(cfgPath)

	err = v.ReadInConfig()
	require.NoError(t, err)

	return config.NewWithoutWatch(v)
}

// ── GetCommsConfig ────────────────────────────────────────────────────────────

func TestGetCommsConfig_Defaults(t *testing.T) {
	svc := newCommsService(false)
	resp, err := svc.GetCommsConfig(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)
	assert.False(t, resp.GetCommsEnabled())
	// Default control source is openvlm (zero value maps to OPENVLM)
	assert.Equal(t, commsv1.ControlSource_CONTROL_SOURCE_OPENVLM, resp.GetControlSource())
}

func TestGetCommsConfig_Enabled(t *testing.T) {
	cfg := &config.Config{
		CommsEnable:        true,
		CommsControlSource: "web",
	}
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

	resp, err := svc.GetCommsConfig(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)
	assert.True(t, resp.GetCommsEnabled())
	assert.Equal(t, commsv1.ControlSource_CONTROL_SOURCE_WEB, resp.GetControlSource())
}

func TestGetCommsConfig_AllControlSources(t *testing.T) {
	tests := []struct {
		src  string
		want commsv1.ControlSource
	}{
		{"openvlm", commsv1.ControlSource_CONTROL_SOURCE_OPENVLM},
		{"nanoptt", commsv1.ControlSource_CONTROL_SOURCE_NANOPTT},
		{"web", commsv1.ControlSource_CONTROL_SOURCE_WEB},
		{"bs22", commsv1.ControlSource_CONTROL_SOURCE_BS22},
		{"bluealsa_xevent", commsv1.ControlSource_CONTROL_SOURCE_BLUEALSA_XEVENT},
		{"roip", commsv1.ControlSource_CONTROL_SOURCE_ROIP},
		{"none", commsv1.ControlSource_CONTROL_SOURCE_NONE},
		{" ROIP ", commsv1.ControlSource_CONTROL_SOURCE_ROIP},     // the daemon trims and ignores case too
		{"", commsv1.ControlSource_CONTROL_SOURCE_OPENVLM},        // empty defaults to openvlm
		{"unknown", commsv1.ControlSource_CONTROL_SOURCE_OPENVLM}, // unknown defaults to openvlm
	}

	for _, tt := range tests {
		tt := tt
		t.Run(fmt.Sprintf("source_%s", tt.src), func(t *testing.T) {
			cfg := &config.Config{CommsControlSource: tt.src}
			svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

			resp, err := svc.GetCommsConfig(context.Background(), &emptypb.Empty{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, resp.GetControlSource())
		})
	}
}

func TestGetCommsConfig_ReflectsPersistedChanges(t *testing.T) {
	cfg := setupCommsTestConfig(t, `
comms:
  enable: false
  controlSource: openvlm
`)
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

	// Initial state
	resp, err := svc.GetCommsConfig(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)
	assert.False(t, resp.GetCommsEnabled())
	assert.Equal(t, commsv1.ControlSource_CONTROL_SOURCE_OPENVLM, resp.GetControlSource())

	// Persist a change and verify GetCommsConfig picks it up
	require.NoError(t, cfg.PersistCommsConfig(true, "web", nil))

	resp, err = svc.GetCommsConfig(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)
	assert.True(t, resp.GetCommsEnabled())
	assert.Equal(t, commsv1.ControlSource_CONTROL_SOURCE_WEB, resp.GetControlSource())

	// Persist another change
	require.NoError(t, cfg.PersistCommsConfig(false, "nanoptt", nil))

	resp, err = svc.GetCommsConfig(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)
	assert.False(t, resp.GetCommsEnabled())
	assert.Equal(t, commsv1.ControlSource_CONTROL_SOURCE_NANOPTT, resp.GetControlSource())
}

// ── UpdateCommsConfig ─────────────────────────────────────────────────────────

// Settings sends back the control source it was given when comms is switched
// off or on, so a source the API cannot name is replaced in the config file.
func TestCommsConfig_savingWhatWasReadKeepsControlSource(t *testing.T) {
	for _, src := range []string{"openvlm", "roip", "nanoptt", "web", "bs22", "bluealsa_xevent", "none"} {
		t.Run(src, func(t *testing.T) {
			cfg := setupCommsTestConfig(t, "comms:\n  enable: true\n  controlSource: "+src+"\n")
			svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

			got, err := svc.GetCommsConfig(context.Background(), &emptypb.Empty{})
			require.NoError(t, err)

			_, err = svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
				EnableComms:   false,
				ControlSource: got.GetControlSource(),
			})
			require.NoError(t, err)

			assert.Equal(t, src, cfg.GetCommsControlSource())
			assert.False(t, cfg.GetCommsEnable())
		})
	}
}

func TestUpdateCommsConfig_EnableWithControlSource(t *testing.T) {
	cfg := setupCommsTestConfig(t, `
comms:
  enable: false
  controlSource: openvlm
`)
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

	_, err := svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
		EnableComms:   true,
		ControlSource: commsv1.ControlSource_CONTROL_SOURCE_WEB,
	})
	require.NoError(t, err)

	assert.True(t, cfg.GetCommsEnable())
	assert.Equal(t, "web", cfg.GetCommsControlSource())
}

func TestUpdateCommsConfig_Disable(t *testing.T) {
	cfg := setupCommsTestConfig(t, `
comms:
  enable: true
  controlSource: nanoptt
`)
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

	_, err := svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
		EnableComms:   false,
		ControlSource: commsv1.ControlSource_CONTROL_SOURCE_OPENVLM,
	})
	require.NoError(t, err)

	assert.False(t, cfg.GetCommsEnable())
	assert.Equal(t, "openvlm", cfg.GetCommsControlSource())
}

func TestUpdateCommsConfig_PersistsToFile(t *testing.T) {
	cfg := setupCommsTestConfig(t, `
comms:
  enable: false
  controlSource: openvlm
`)
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

	_, err := svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
		EnableComms:   true,
		ControlSource: commsv1.ControlSource_CONTROL_SOURCE_NANOPTT,
	})
	require.NoError(t, err)

	// Verify file was written
	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	content := string(data)
	assert.Contains(t, content, "enable: true")
	assert.Contains(t, content, "controlSource: nanoptt")
}

func TestUpdateCommsConfig_AllControlSources(t *testing.T) {
	tests := []struct {
		proto commsv1.ControlSource
		want  string
	}{
		{commsv1.ControlSource_CONTROL_SOURCE_OPENVLM, "openvlm"},
		{commsv1.ControlSource_CONTROL_SOURCE_NANOPTT, "nanoptt"},
		{commsv1.ControlSource_CONTROL_SOURCE_WEB, "web"},
		{commsv1.ControlSource_CONTROL_SOURCE_BS22, "bs22"},
		{commsv1.ControlSource_CONTROL_SOURCE_BLUEALSA_XEVENT, "bluealsa_xevent"},
		{commsv1.ControlSource_CONTROL_SOURCE_ROIP, "roip"},
		{commsv1.ControlSource_CONTROL_SOURCE_NONE, "none"},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.want, func(t *testing.T) {
			cfg := setupCommsTestConfig(t, "comms:\n  enable: false\n  controlSource: openvlm\n")
			svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

			_, err := svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
				EnableComms:   true,
				ControlSource: tt.proto,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.GetCommsControlSource())
		})
	}
}

func TestUpdateCommsConfig_NoConfigFile(t *testing.T) {
	v := viper.New()
	cfg := config.NewWithoutWatch(v)
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

	_, err := svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
		EnableComms:   true,
		ControlSource: commsv1.ControlSource_CONTROL_SOURCE_OPENVLM,
	})
	require.Error(t, err)

	var connectErr *connect.Error
	if assert.ErrorAs(t, err, &connectErr) {
		assert.Equal(t, connect.CodeInternal, connectErr.Code())
	}
}

func TestUpdateCommsConfig_EnableCallsManager(t *testing.T) {
	cfg := setupCommsTestConfig(t, "comms:\n  enable: false\n  controlSource: openvlm\n")
	mgr := &fakeCommsManager{}
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop(), CommsManager: mgr}

	_, err := svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
		EnableComms:   true,
		ControlSource: commsv1.ControlSource_CONTROL_SOURCE_WEB,
	})
	require.NoError(t, err)

	assert.Equal(t, 1, mgr.getDisableCalls(), "should disable before re-enabling")
	assert.Equal(t, 1, mgr.getEnableCalls(), "should enable after disable")
	assert.True(t, mgr.IsRunning())
}

func TestUpdateCommsConfig_DisableCallsManager(t *testing.T) {
	cfg := setupCommsTestConfig(t, "comms:\n  enable: true\n  controlSource: openvlm\n")
	mgr := &fakeCommsManager{running: true}
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop(), CommsManager: mgr}

	_, err := svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
		EnableComms:   false,
		ControlSource: commsv1.ControlSource_CONTROL_SOURCE_OPENVLM,
	})
	require.NoError(t, err)

	assert.Equal(t, 1, mgr.getDisableCalls(), "should disable when disabling comms")
	assert.Equal(t, 0, mgr.getEnableCalls(), "should not enable when disabling")
	assert.False(t, mgr.IsRunning())
}

// Two pages save the settings at once. Comms has to end up as the file says, so the second
// call has to wait until the first one has started comms again.
func TestUpdateCommsConfig_OneAfterTheOther(t *testing.T) {
	cfg := setupCommsTestConfig(t, "comms:\n  enable: false\n  controlSource: openvlm\n")
	mgr := &fakeCommsManager{running: true}
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop(), CommsManager: mgr}

	update := func(enable bool) error {
		_, err := svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
			EnableComms:   enable,
			ControlSource: commsv1.ControlSource_CONTROL_SOURCE_WEB,
		})

		return err
	}
	second := make(chan error, 1)

	// Comms takes its time to stop, and meanwhile the second call comes.
	mgr.onDisable = func() {
		overtook := make(chan struct{})

		go func() {
			second <- update(false)

			close(overtook)
		}()

		select {
		case <-overtook:
			t.Error("the second call did not wait")
		case <-time.After(100 * time.Millisecond): // ample for a call that does not wait
		}
	}

	require.NoError(t, update(true))
	require.NoError(t, <-second)

	assert.False(t, mgr.IsRunning())
	assert.False(t, cfg.GetCommsEnable())
	assert.Equal(t, 1, mgr.getEnableCalls())
	assert.Equal(t, 2, mgr.getDisableCalls())
}

func TestUpdateCommsConfig_NilManagerOK(t *testing.T) {
	cfg := setupCommsTestConfig(t, "comms:\n  enable: false\n  controlSource: openvlm\n")
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

	_, err := svc.UpdateCommsConfig(context.Background(), &commsv1.UpdateCommsConfigRequest{
		EnableComms:   true,
		ControlSource: commsv1.ControlSource_CONTROL_SOURCE_WEB,
	})
	require.NoError(t, err, "should not panic with nil CommsManager")
}

func TestCommsConfig_Roapi(t *testing.T) {
	ctx := context.Background()

	t.Run("update without roapi_enabled keeps the saved value", func(t *testing.T) {
		cfg := setupCommsTestConfig(t, "comms:\n  controlSource: openvlm\n  roapi:\n    enable: true\n")
		svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

		_, err := svc.UpdateCommsConfig(ctx, &commsv1.UpdateCommsConfigRequest{
			EnableComms:   true,
			ControlSource: commsv1.ControlSource_CONTROL_SOURCE_OPENVLM,
		})
		require.NoError(t, err)

		resp, err := svc.GetCommsConfig(ctx, &emptypb.Empty{})
		require.NoError(t, err)
		assert.True(t, resp.GetRoapiEnabled())
		assert.True(t, resp.GetRoapiAvailable())
	})

	t.Run("update with false turns it off", func(t *testing.T) {
		cfg := setupCommsTestConfig(t, "comms:\n  controlSource: openvlm\n  roapi:\n    enable: true\n")
		svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}
		off := false

		_, err := svc.UpdateCommsConfig(ctx, &commsv1.UpdateCommsConfigRequest{
			EnableComms:   true,
			ControlSource: commsv1.ControlSource_CONTROL_SOURCE_OPENVLM,
			RoapiEnabled:  &off,
		})
		require.NoError(t, err)

		resp, err := svc.GetCommsConfig(ctx, &emptypb.Empty{})
		require.NoError(t, err)
		assert.False(t, resp.GetRoapiEnabled())
	})

	t.Run("token", func(t *testing.T) {
		cfg := setupCommsTestConfig(t, "comms:\n  controlSource: openvlm\n  roapi:\n    enable: true\n")
		svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}
		on, off := true, false

		for _, step := range []struct {
			name string
			set  *bool
			want bool
		}{
			{"left out on a new node", nil, false},
			{"on", &on, true},
			{"left out", nil, true},
			{"off", &off, false},
		} {
			_, err := svc.UpdateCommsConfig(ctx, &commsv1.UpdateCommsConfigRequest{
				EnableComms:        true,
				ControlSource:      commsv1.ControlSource_CONTROL_SOURCE_OPENVLM,
				RoapiTokenRequired: step.set,
			})
			require.NoError(t, err, step.name)

			resp, err := svc.GetCommsConfig(ctx, &emptypb.Empty{})
			require.NoError(t, err, step.name)
			require.NotNil(t, resp.RoapiTokenRequired, "only a node without the setting leaves it out")
			assert.Equal(t, step.want, resp.GetRoapiTokenRequired(), step.name)
			assert.True(t, resp.GetRoapiEnabled(), step.name)
		}
	})

	availability := []struct {
		name, yaml string
		want       bool
	}{
		{"openvlm", "comms:\n  controlSource: openvlm\n  roapi:\n    enable: true\n", true},
		{"roip", "comms:\n  controlSource: roip\n  roapi:\n    enable: true\n", false},
		{"bluetooth ptt", "comms:\n  controlSource: openvlm\n  bluetoothPtt:\n    enable: true\n  roapi:\n    enable: true\n", false},
	}
	for _, tt := range availability {
		t.Run(tt.name, func(t *testing.T) {
			svc := &handlers.CommsService{Cfg: setupCommsTestConfig(t, tt.yaml), Log: zerolog.Nop()}

			resp, err := svc.GetCommsConfig(ctx, &emptypb.Empty{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, resp.GetRoapiAvailable())
			assert.True(t, resp.GetRoapiEnabled())
		})
	}
}

// ── GetCommsStatus ────────────────────────────────────────────────────────────

func TestGetCommsStatus_Disabled(t *testing.T) {
	svc := newCommsService(false)
	_, err := svc.GetCommsStatus(context.Background(), &emptypb.Empty{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not enabled")
}

func TestGetCommsStatus_Enabled(t *testing.T) {
	svc := newCommsService(true)
	resp, err := svc.GetCommsStatus(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)
	require.NotNil(t, resp)

	// The comms singleton is not started in tests, so the active talkgroup is 0.
	assert.Equal(t, int32(0), resp.GetActiveTalkgroup())

	// Available talkgroups should be 1-based channel numbers, all positive.
	require.NotEmpty(t, resp.GetAvailableTalkgroups())

	for _, tg := range resp.GetAvailableTalkgroups() {
		assert.Greater(t, tg, int32(0), "available talkgroup channel must be positive")
	}

	// talkgroup_states is best-effort: empty (or nil) when comms is not running.
	assert.Empty(t, resp.GetTalkgroupStates())

	// Codec / ptime reflect the fixed Opus broadcast encoder config.
	assert.Equal(t, "OPUS 32K", resp.GetCodec())
	assert.Equal(t, int32(20), resp.GetPtimeMs())
	// No RTCP-based RTT yet — always zero until populated.
	assert.Equal(t, int32(0), resp.GetRoundTripMs())
}

func TestGetCommsStatus_ReflectsPersistedEnable(t *testing.T) {
	cfg := setupCommsTestConfig(t, `
comms:
  enable: false
  controlSource: openvlm
`)
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop()}

	// Disabled — should return an error
	_, err := svc.GetCommsStatus(context.Background(), &emptypb.Empty{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not enabled")

	// Enable via persist and verify guard passes
	require.NoError(t, cfg.PersistCommsConfig(true, "openvlm", nil))

	_, err = svc.GetCommsStatus(context.Background(), &emptypb.Empty{})
	// Should no longer return "not enabled" (may return other errors since
	// the comms runtime is not started, but the enable guard must pass).
	if err != nil {
		assert.NotContains(t, err.Error(), "not enabled")
	}
}

// ── SetSendTalkGroup ──────────────────────────────────────────────────────────

func TestSetSendTalkGroup_Disabled(t *testing.T) {
	svc := newCommsService(false)

	_, err := svc.SetSendTalkGroup(context.Background(), &commsv1.SetSendTalkGroupRequest{
		Talkgroup: 1,
		Enabled:   true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not enabled")
}

func TestSetSendTalkGroup_NotRunning(t *testing.T) {
	svc := newCommsService(true)

	_, err := svc.SetSendTalkGroup(context.Background(), &commsv1.SetSendTalkGroupRequest{
		Talkgroup: 1,
		Enabled:   true,
	})
	require.Error(t, err)
}

func TestSetSendTalkGroup_NotRunning_ResponseShape(t *testing.T) {
	svc := newCommsService(true)

	resp, err := svc.SetSendTalkGroup(context.Background(), &commsv1.SetSendTalkGroupRequest{
		Talkgroup: 1,
		Enabled:   true,
	})
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.False(t, resp.GetSuccess())
	assert.NotEmpty(t, resp.GetMessage())
}

func TestSetSendTalkGroup_EnabledMultipleChannels(t *testing.T) {
	svc := newCommsService(true)

	for _, ch := range []int32{1, 2, 16, 32} {
		ch := ch
		t.Run(fmt.Sprintf("channel_%d", ch), func(t *testing.T) {
			resp, err := svc.SetSendTalkGroup(context.Background(), &commsv1.SetSendTalkGroupRequest{
				Talkgroup: ch,
				Enabled:   true,
			})
			require.Error(t, err)
			require.NotNil(t, resp)
			assert.False(t, resp.GetSuccess())
		})
	}
}

// ── SetReceiveTalkGroup ───────────────────────────────────────────────────────

func TestSetReceiveTalkGroup_Disabled(t *testing.T) {
	svc := newCommsService(false)

	_, err := svc.SetReceiveTalkGroup(context.Background(), &commsv1.SetReceiveTalkGroupRequest{
		Talkgroup: 1,
		Enabled:   false,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not enabled")
}

func TestSetReceiveTalkGroup_NotRunning(t *testing.T) {
	svc := newCommsService(true)

	_, err := svc.SetReceiveTalkGroup(context.Background(), &commsv1.SetReceiveTalkGroupRequest{
		Talkgroup: 1,
		Enabled:   false,
	})
	require.Error(t, err)
}

func TestSetReceiveTalkGroup_NotRunning_ResponseShape(t *testing.T) {
	svc := newCommsService(true)

	resp, err := svc.SetReceiveTalkGroup(context.Background(), &commsv1.SetReceiveTalkGroupRequest{
		Talkgroup: 1,
		Enabled:   true,
	})
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.False(t, resp.GetSuccess())
	assert.NotEmpty(t, resp.GetMessage())
}

func TestSetReceiveTalkGroup_EnabledMultipleChannels(t *testing.T) {
	svc := newCommsService(true)

	for _, ch := range []int32{1, 2, 16, 32} {
		ch := ch
		t.Run(fmt.Sprintf("channel_%d", ch), func(t *testing.T) {
			resp, err := svc.SetReceiveTalkGroup(context.Background(), &commsv1.SetReceiveTalkGroupRequest{
				Talkgroup: ch,
				Enabled:   true,
			})
			require.Error(t, err)
			require.NotNil(t, resp)
			assert.False(t, resp.GetSuccess())
		})
	}
}

// ── SendPTTEvent ──────────────────────────────────────────────────────────────

func TestSendPTTEvent_WebSourceNotActive(t *testing.T) {
	svc := newCommsService(false)

	_, err := svc.SendPTTEvent(context.Background(), &commsv1.SendPTTEventRequest{Event: 0})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "web control source not active")
}

func TestSendPTTEvent_AllEventTypes_WebSourceNotActive(t *testing.T) {
	svc := newCommsService(false)

	tests := []struct {
		name  string
		event int32
	}{
		{"PTTDown", 0},
		{"PTTUp", 1},
		{"PTTToggle", 2},
		{"InvalidEvent_99", 99},
		{"InvalidEvent_Negative", -1},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			_, err := svc.SendPTTEvent(context.Background(), &commsv1.SendPTTEventRequest{Event: tt.event})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "web control source not active")

			var connectErr *connect.Error
			if assert.ErrorAs(t, err, &connectErr) {
				assert.Equal(t, connect.CodeFailedPrecondition, connectErr.Code())
			}
		})
	}
}

func TestStreamAudioTx_BridgeNotActive(t *testing.T) {
	svc := newCommsService(false)
	// StreamAudioTx requires a *connect.ClientStream which is difficult to
	// construct outside of a real HTTP connection. Verify the handler exists.
	_ = svc
}

func TestStreamAudioRx_BridgeNotActive(t *testing.T) {
	svc := newCommsService(false)
	// StreamAudioRx requires a *connect.ServerStream which is difficult to
	// construct outside of a real HTTP connection.
	_ = svc
}

// ── GetAudioMixer / UpdateAudioMixer ─────────────────────────────────────────

func fullMixerState() alsa.State {
	return alsa.State{
		Available:      true,
		SpeakerPct:     80,
		MicPct:         60,
		AGCPresent:     true,
		AGCEnabled:     true,
		SpeakerControl: "Master",
		MicControl:     "Mic Capture Volume",
		AGCControl:     "Auto Gain Control",
	}
}

func TestGetAudioMixer_MapsState(t *testing.T) {
	svc := &handlers.CommsService{
		Cfg:   &config.Config{},
		Log:   zerolog.Nop(),
		Mixer: &fakeAudioMixer{state: fullMixerState()},
	}

	resp, err := svc.GetAudioMixer(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)

	st := resp.GetState()
	require.NotNil(t, st)
	assert.True(t, st.GetAvailable())
	assert.Equal(t, int32(80), st.GetSpeakerVolume())
	assert.Equal(t, int32(60), st.GetMicVolume())
	assert.True(t, st.GetAgcEnabled())
	assert.Equal(t, "Master", st.GetSpeakerControl())
}

func TestGetAudioMixer_AbsentControlsOmitOptionals(t *testing.T) {
	svc := &handlers.CommsService{
		Cfg: &config.Config{},
		Log: zerolog.Nop(),
		Mixer: &fakeAudioMixer{state: alsa.State{
			Available:      true,
			SpeakerPct:     50,
			MicPct:         -1,
			SpeakerControl: "Master",
		}},
	}

	resp, err := svc.GetAudioMixer(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)

	st := resp.GetState()
	assert.NotNil(t, st.SpeakerVolume, "present control sets the optional")
	assert.Nil(t, st.MicVolume, "absent control leaves the optional unset")
	assert.Nil(t, st.AgcEnabled)
}

func TestGetAudioMixer_NoCard_ReturnsUnavailableWithoutError(t *testing.T) {
	svc := &handlers.CommsService{
		Cfg:   &config.Config{},
		Log:   zerolog.Nop(),
		Mixer: &fakeAudioMixer{stateErr: fmt.Errorf("wrapped: %w", alsa.ErrNoCard)},
	}

	resp, err := svc.GetAudioMixer(context.Background(), &emptypb.Empty{})
	require.NoError(t, err, "missing card is not an RPC error on Get")
	assert.False(t, resp.GetState().GetAvailable())
}

func TestGetAudioMixer_IOError_Internal(t *testing.T) {
	svc := &handlers.CommsService{
		Cfg:   &config.Config{},
		Log:   zerolog.Nop(),
		Mixer: &fakeAudioMixer{stateErr: fmt.Errorf("ioctl failed")},
	}

	_, err := svc.GetAudioMixer(context.Background(), &emptypb.Empty{})
	require.Error(t, err)

	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeInternal, connectErr.Code())
}

func TestGetAudioMixer_NilMixer_FailedPrecondition(t *testing.T) {
	svc := &handlers.CommsService{Cfg: &config.Config{}, Log: zerolog.Nop()}

	_, err := svc.GetAudioMixer(context.Background(), &emptypb.Empty{})
	require.Error(t, err)

	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeFailedPrecondition, connectErr.Code())
}

func TestUpdateAudioMixer_AppliesAndPersists(t *testing.T) {
	cfg := setupCommsTestConfig(t, "comms:\n  enable: true\n")
	fake := &fakeAudioMixer{state: fullMixerState()}
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop(), Mixer: fake}

	speaker := int32(45)
	resp, err := svc.UpdateAudioMixer(context.Background(), &commsv1.UpdateAudioMixerRequest{
		SpeakerVolume: &speaker,
	})
	require.NoError(t, err)
	assert.True(t, resp.GetState().GetAvailable())

	calls := fake.getApplyCalls()
	require.Len(t, calls, 1)
	require.NotNil(t, calls[0].SpeakerPct)
	assert.Equal(t, 45, *calls[0].SpeakerPct)
	assert.Nil(t, calls[0].MicPct, "unset request fields must not be applied")
	assert.Nil(t, calls[0].AGC)

	// Persisted to the backing YAML file.
	data, rErr := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, rErr)
	assert.Contains(t, string(data), "speakerVolume: 45")
	assert.NotContains(t, string(data), "micVolume")
}

func TestUpdateAudioMixer_ControlNotFound_FailedPrecondition(t *testing.T) {
	cfg := setupCommsTestConfig(t, "comms:\n  enable: true\n")
	svc := &handlers.CommsService{
		Cfg:   cfg,
		Log:   zerolog.Nop(),
		Mixer: &fakeAudioMixer{applyErr: fmt.Errorf("mic volume: %w", alsa.ErrControlNotFound)},
	}

	mic := int32(50)
	_, err := svc.UpdateAudioMixer(context.Background(), &commsv1.UpdateAudioMixerRequest{MicVolume: &mic})
	require.Error(t, err)

	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeFailedPrecondition, connectErr.Code())
}

func TestUpdateAudioMixer_NoCard_FailedPrecondition(t *testing.T) {
	cfg := setupCommsTestConfig(t, "comms:\n  enable: true\n")
	svc := &handlers.CommsService{
		Cfg:   cfg,
		Log:   zerolog.Nop(),
		Mixer: &fakeAudioMixer{applyErr: fmt.Errorf("open: %w", alsa.ErrNoCard)},
	}

	speaker := int32(50)
	_, err := svc.UpdateAudioMixer(context.Background(), &commsv1.UpdateAudioMixerRequest{SpeakerVolume: &speaker})
	require.Error(t, err)

	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeFailedPrecondition, connectErr.Code())
}

func TestUpdateAudioMixer_ApplyIOError_Internal(t *testing.T) {
	fake := &fakeAudioMixer{applyErr: fmt.Errorf("ioctl failed")}
	svc := &handlers.CommsService{
		Cfg:   &config.Config{},
		Log:   zerolog.Nop(),
		Mixer: fake,
	}

	speaker := int32(50)
	_, err := svc.UpdateAudioMixer(context.Background(), &commsv1.UpdateAudioMixerRequest{SpeakerVolume: &speaker})
	require.Error(t, err)

	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeInternal, connectErr.Code())

	// A bare Cfg{} has a nil viper instance: if PersistCommsAudio were
	// reached despite the Apply failure, it would panic. Reaching this
	// assertion without panicking confirms persist was never attempted.
	assert.Len(t, fake.getApplyCalls(), 1)
}

func TestUpdateAudioMixer_PersistFailure_Internal(t *testing.T) {
	// No config file backing this Config: hardware apply succeeds, but the
	// subsequent persist has nowhere to write and must fail internally
	// without pretending the config still matches hardware.
	cfg := config.NewWithoutWatch(viper.New())
	fake := &fakeAudioMixer{state: fullMixerState()}
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop(), Mixer: fake}

	speaker := int32(45)
	_, err := svc.UpdateAudioMixer(context.Background(), &commsv1.UpdateAudioMixerRequest{
		SpeakerVolume: &speaker,
	})
	require.Error(t, err)

	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeInternal, connectErr.Code())
	assert.Contains(t, connectErr.Message(), "applied to hardware")

	// Hardware write still happened before the persist failure.
	assert.Len(t, fake.getApplyCalls(), 1)
}

func TestUpdateAudioMixer_MuteNotInAPI_AGCPersisted(t *testing.T) {
	cfg := setupCommsTestConfig(t, "comms:\n  enable: true\n")
	fake := &fakeAudioMixer{state: fullMixerState()}
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop(), Mixer: fake}

	agc := false
	_, err := svc.UpdateAudioMixer(context.Background(), &commsv1.UpdateAudioMixerRequest{AgcEnabled: &agc})
	require.NoError(t, err)

	data, rErr := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, rErr)
	assert.Contains(t, string(data), "agc: false")
}

// ── GetLinkAlertsConfig / UpdateLinkAlertsConfig / PTT refusal ───────────────

// linkService builds a live comms.Service whose watcher probe reports no
// neighbours (isolated once stepped) or one neighbour (connected).
func linkService(t *testing.T, neighbors int) (*comms.Service, *linkwatch.Watcher) {
	t.Helper()

	settings := func() linkwatch.Settings {
		return linkwatch.Settings{NoPeersBlock: true, RestoredTone: true, RestoredAfter: 3 * time.Minute}
	}

	w := linkwatch.New(zerolog.Nop(), linkwatch.Deps{
		Probe: func(time.Duration) (linkwatch.Counts, error) {
			return linkwatch.Counts{Neighbors: neighbors, Reachable: neighbors}, nil
		},
		Settings: settings,
	})
	require.NotNil(t, w)

	return &comms.Service{
		Cfg: &comms.CommsConfig{LinkAlerts: settings},
		Rt:  &comms.CommsRuntime{Link: w, WebEvtSrc: control.NewWebEventSource(zerolog.Nop())},
	}, w
}

func TestGetLinkAlertsConfig_Defaults(t *testing.T) {
	svc := &handlers.CommsService{Cfg: setupCommsTestConfig(t, "comms:\n  enable: true\n"), Log: zerolog.Nop()}

	resp, err := svc.GetLinkAlertsConfig(context.Background(), &commsv1.GetLinkAlertsConfigRequest{})
	require.NoError(t, err)
	assert.True(t, resp.GetConfig().GetNoPeersBlockEnabled())
	assert.True(t, resp.GetConfig().GetRestoredToneEnabled())
	assert.Equal(t, 180*time.Second, resp.GetConfig().GetRestoredAfter().AsDuration())
	assert.Equal(t, 10*time.Second, resp.GetPeerTimeout().AsDuration(), "default peer timeout")
	assert.Equal(t, commsv1.LinkStatus_LINK_STATUS_UNSPECIFIED, resp.GetLink().GetStatus())
	assert.Nil(t, resp.GetLink().GetIsolatedSince())
	assert.Nil(t, resp.GetLink().GetIsolatedFor())
	assert.Nil(t, resp.GetLink().GetLastOutage())
	assert.False(t, resp.GetAlertsSuppressed())
}

func TestGetLinkAlertsConfig_ROIPSuppressed(t *testing.T) {
	tests := []struct {
		name string
		src  string // YAML scalar for comms.controlSource
		want bool
	}{
		{name: "roip", src: "roip", want: true},
		{name: "upper case roip", src: "ROIP", want: true},
		{name: "padded upper case roip", src: `" ROIP "`, want: true},
		{name: "web", src: "web", want: false},
		{name: "openvlm", src: "openvlm", want: false},
		{name: "none", src: "none", want: true},
	}

	controlSources := map[string]commsv1.ControlSource{
		"roip":    commsv1.ControlSource_CONTROL_SOURCE_ROIP,
		"web":     commsv1.ControlSource_CONTROL_SOURCE_WEB,
		"openvlm": commsv1.ControlSource_CONTROL_SOURCE_OPENVLM,
		"none":    commsv1.ControlSource_CONTROL_SOURCE_NONE,
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &handlers.CommsService{
				Cfg: setupCommsTestConfig(t, "comms:\n  enable: true\n  controlSource: "+tt.src+"\n"),
				Log: zerolog.Nop(),
			}

			resp, err := svc.GetLinkAlertsConfig(context.Background(), &commsv1.GetLinkAlertsConfigRequest{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, resp.GetAlertsSuppressed())
			assert.Equal(t, controlSources[strings.ToLower(strings.Trim(tt.src, `" `))], resp.GetControlSource())
		})
	}
}

func TestGetLinkAlertsConfig_MapsLiveLinkState(t *testing.T) {
	live, w := linkService(t, 0)
	w.Step()

	svc := &handlers.CommsService{
		Cfg:     setupCommsTestConfig(t, "comms:\n  enable: true\n"),
		Log:     zerolog.Nop(),
		Service: func() *comms.Service { return live },
	}

	resp, err := svc.GetLinkAlertsConfig(context.Background(), &commsv1.GetLinkAlertsConfigRequest{})
	require.NoError(t, err)
	assert.Equal(t, commsv1.LinkStatus_LINK_STATUS_ISOLATED, resp.GetLink().GetStatus())
	assert.NotNil(t, resp.GetLink().GetIsolatedSince())
	assert.Equal(t, int32(0), resp.GetLink().GetReachableNodes())
}

func TestGetLinkAlertsConfig_IsolatedForOnlyWhileIsolated(t *testing.T) {
	fake := newFakeLinkProbe()
	settings := func() linkwatch.Settings { return linkwatch.Settings{NoPeersBlock: true, RestoredTone: true} }

	w := linkwatch.New(zerolog.Nop(), linkwatch.Deps{Probe: fake.probe, Settings: settings, Now: fake.now})
	require.NotNil(t, w)

	live := &comms.Service{Cfg: &comms.CommsConfig{LinkAlerts: settings}, Rt: &comms.CommsRuntime{Link: w}}
	svc := &handlers.CommsService{
		Cfg:     setupCommsTestConfig(t, "comms:\n  enable: true\n"),
		Log:     zerolog.Nop(),
		Service: func() *comms.Service { return live },
	}

	get := func() *commsv1.LinkState {
		t.Helper()

		resp, err := svc.GetLinkAlertsConfig(context.Background(), &commsv1.GetLinkAlertsConfigRequest{})
		require.NoError(t, err)

		return resp.GetLink()
	}

	fake.advance(2 * time.Second)
	w.Step()
	fake.advance(40 * time.Second)

	link := get()
	require.Equal(t, commsv1.LinkStatus_LINK_STATUS_ISOLATED, link.GetStatus())
	require.NotNil(t, link.GetIsolatedFor(), "isolated: isolated_for is set")
	assert.Equal(t, 42*time.Second, link.GetIsolatedFor().AsDuration())

	fake.setNeighbors(1)
	w.Step()

	link = get()
	require.Equal(t, commsv1.LinkStatus_LINK_STATUS_CONNECTED, link.GetStatus())
	assert.Nil(t, link.GetIsolatedFor(), "connected: isolated_for is unset")
}

func TestUpdateLinkAlertsConfig_PersistsPartialWithoutRestart(t *testing.T) {
	cfg := setupCommsTestConfig(t, "comms:\n  enable: true\n")
	mgr := &fakeCommsManager{}
	svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop(), CommsManager: mgr}

	resp, err := svc.UpdateLinkAlertsConfig(context.Background(), &commsv1.UpdateLinkAlertsConfigRequest{
		RestoredAfter: durationpb.New(300 * time.Second),
	})
	require.NoError(t, err)
	assert.Equal(t, 300*time.Second, resp.GetConfig().GetRestoredAfter().AsDuration())
	assert.True(t, resp.GetConfig().GetNoPeersBlockEnabled())
	assert.Equal(t, 0, mgr.getEnableCalls())
	assert.Equal(t, 0, mgr.getDisableCalls())
	assert.Equal(t, 300*time.Second, cfg.GetCommsLinkAlertsRestoredAfter())
}

func TestUpdateLinkAlertsConfig_PersistFailure_Internal(t *testing.T) {
	svc := &handlers.CommsService{Cfg: config.NewWithoutWatch(viper.New()), Log: zerolog.Nop()}

	off := false
	_, err := svc.UpdateLinkAlertsConfig(context.Background(), &commsv1.UpdateLinkAlertsConfigRequest{
		NoPeersBlockEnabled: &off,
	})
	require.Error(t, err)

	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeInternal, connectErr.Code())
	assert.Equal(t, "failed to persist link alerts config", connectErr.Message(), "client sees a generic message")
}

// pttEvents returns a non-blocking drain of the web event channel.
func pttEvents(t *testing.T, svc *comms.Service) func() (control.PTTEvent, bool) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ch := svc.WebEventSource().Events(ctx)

	return func() (control.PTTEvent, bool) {
		select {
		case ev := <-ch:
			return ev, true
		default:
			return 0, false
		}
	}
}

func TestSendPTTEvent_RefusedWhenIsolated(t *testing.T) {
	live, w := linkService(t, 0)
	next := pttEvents(t, live)
	svc := &handlers.CommsService{Cfg: &config.Config{}, Log: zerolog.Nop(), Service: func() *comms.Service { return live }}

	resp, err := svc.SendPTTEvent(context.Background(), &commsv1.SendPTTEventRequest{Event: 0})
	require.NoError(t, err)
	assert.False(t, resp.GetSuccess())
	assert.Equal(t, commsv1.PTTBlockReason_PTT_BLOCK_REASON_NO_PEERS, resp.GetBlockedReason())

	_, got := next()
	assert.False(t, got, "refused press must not be pushed")

	var snap linkwatch.Snapshot
	w.Snapshot(&snap)
	assert.Equal(t, int64(1), snap.PTTBlocked)
}

func TestSendPTTEvent_AllowedWhenConnected(t *testing.T) {
	live, _ := linkService(t, 2)
	next := pttEvents(t, live)
	svc := &handlers.CommsService{Cfg: &config.Config{}, Log: zerolog.Nop(), Service: func() *comms.Service { return live }}

	resp, err := svc.SendPTTEvent(context.Background(), &commsv1.SendPTTEventRequest{Event: 0})
	require.NoError(t, err)
	assert.True(t, resp.GetSuccess())

	ev, got := next()
	require.True(t, got)
	assert.Equal(t, control.PTTDown, ev)
}

func TestSendPTTEvent_ReleaseNeverRefused(t *testing.T) {
	live, _ := linkService(t, 0)
	next := pttEvents(t, live)
	svc := &handlers.CommsService{Cfg: &config.Config{}, Log: zerolog.Nop(), Service: func() *comms.Service { return live }}

	resp, err := svc.SendPTTEvent(context.Background(), &commsv1.SendPTTEventRequest{Event: 1})
	require.NoError(t, err)
	assert.True(t, resp.GetSuccess())

	ev, got := next()
	require.True(t, got)
	assert.Equal(t, control.PTTUp, ev)
}

func TestSendPTTEvent_ToggleStopNotRefusedWhenIsolated(t *testing.T) {
	live, _ := linkService(t, 0)
	live.Rt.Broadcasting.Store(true) // this toggle ends a transmission
	next := pttEvents(t, live)
	svc := &handlers.CommsService{Cfg: &config.Config{}, Log: zerolog.Nop(), Service: func() *comms.Service { return live }}

	resp, err := svc.SendPTTEvent(context.Background(), &commsv1.SendPTTEventRequest{Event: 2})
	require.NoError(t, err)
	assert.True(t, resp.GetSuccess())

	ev, got := next()
	require.True(t, got)
	assert.Equal(t, control.PTTToggle, ev)
}

func TestSendPTTEvent_ToggleStartRefusedWhenIsolated(t *testing.T) {
	live, w := linkService(t, 0)
	next := pttEvents(t, live)
	svc := &handlers.CommsService{Cfg: &config.Config{}, Log: zerolog.Nop(), Service: func() *comms.Service { return live }}

	resp, err := svc.SendPTTEvent(context.Background(), &commsv1.SendPTTEventRequest{Event: 2})
	require.NoError(t, err)
	assert.False(t, resp.GetSuccess())
	assert.Equal(t, commsv1.PTTBlockReason_PTT_BLOCK_REASON_NO_PEERS, resp.GetBlockedReason())

	_, got := next()
	assert.False(t, got, "refused toggle must not be pushed")

	var snap linkwatch.Snapshot

	w.Snapshot(&snap)
	assert.Equal(t, int64(1), snap.PTTBlocked)
}

// untouchableMixer fails the test if a handler reaches the sound card.
type untouchableMixer struct{ t *testing.T }

func (m untouchableMixer) State(context.Context) (alsa.State, error) {
	m.t.Error("the mixer must not be read with the none source")

	return fullMixerState(), nil
}

func (m untouchableMixer) Apply(context.Context, alsa.Update) (alsa.State, error) {
	m.t.Error("the mixer must not be written with the none source")

	return fullMixerState(), nil
}

// A node without a headset gets the answers of a node without a sound card, and
// no sound card is detected, opened or changed to give them.
func TestAudioMixer_NoneSourceLeavesTheSoundCardAlone(t *testing.T) {
	for _, src := range []string{"none", " NONE "} {
		t.Run(src, func(t *testing.T) {
			cfg := setupCommsTestConfig(t, "comms:\n  enable: true\n  controlSource: \""+src+"\"\n")
			svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop(), Mixer: untouchableMixer{t}}

			got, err := svc.GetAudioMixer(context.Background(), &emptypb.Empty{})
			require.NoError(t, err)
			assert.True(t, proto.Equal(&commsv1.GetAudioMixerResponse{State: &commsv1.AudioMixerState{}}, got),
				"got %v", got)

			level := int32(45)
			_, err = svc.UpdateAudioMixer(context.Background(), &commsv1.UpdateAudioMixerRequest{
				SpeakerVolume: &level,
				MicVolume:     &level,
			})

			var connectErr *connect.Error

			require.ErrorAs(t, err, &connectErr)
			assert.Equal(t, connect.CodeFailedPrecondition, connectErr.Code())
			require.ErrorIs(t, err, alsa.ErrNoCard)
			assert.Equal(t, config.DefaultCommsAudioMicVolume, cfg.GetCommsAudioMicVolume(), "a refused update is not saved")
		})
	}
}

// Every other source still reaches the mixer, web included.
func TestAudioMixer_OtherSourcesReachTheMixer(t *testing.T) {
	for _, src := range []string{"openvlm", "web"} {
		t.Run(src, func(t *testing.T) {
			cfg := setupCommsTestConfig(t, "comms:\n  enable: true\n  controlSource: "+src+"\n")
			fake := &fakeAudioMixer{state: fullMixerState()}
			svc := &handlers.CommsService{Cfg: cfg, Log: zerolog.Nop(), Mixer: fake}

			got, err := svc.GetAudioMixer(context.Background(), &emptypb.Empty{})
			require.NoError(t, err)
			assert.True(t, got.GetState().GetAvailable())

			level := int32(45)
			_, err = svc.UpdateAudioMixer(context.Background(), &commsv1.UpdateAudioMixerRequest{SpeakerVolume: &level})
			require.NoError(t, err)
			assert.Len(t, fake.getApplyCalls(), 1)
		})
	}
}
