package comms

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/control/alsa"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/openmanet/openmanetd/internal/comms/talkgroup"
	"github.com/openmanet/openmanetd/internal/config"
	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStartFunc returns a startFunc that blocks until ctx is canceled and
// records whether it was called.
func fakeStartFunc(called *atomic.Bool) func(*CommsConfig) startFunc {
	return func(_ *CommsConfig) startFunc {
		return func(ctx context.Context) error {
			called.Store(true)
			<-ctx.Done()

			return nil
		}
	}
}

func newTestManager() (*CommsManager, *atomic.Bool) {
	var called atomic.Bool

	m := &CommsManager{
		logger:  zerolog.Nop(),
		buildFn: func() *CommsConfig { return &CommsConfig{} },
		startFn: fakeStartFunc(&called),
	}

	return m, &called
}

func TestCommsManager_EnableDisable(t *testing.T) {
	m, called := newTestManager()

	if err := m.Enable(); err != nil {
		t.Fatalf("Enable() error: %v", err)
	}

	// Give goroutine a moment to start
	time.Sleep(20 * time.Millisecond)

	if !called.Load() {
		t.Fatal("expected start function to be called")
	}

	if !m.IsRunning() {
		t.Fatal("expected IsRunning() to be true after Enable")
	}

	m.Disable()

	if m.IsRunning() {
		t.Fatal("expected IsRunning() to be false after Disable")
	}
}

func TestCommsManager_EnableIdempotent(t *testing.T) {
	m, _ := newTestManager()

	if err := m.Enable(); err != nil {
		t.Fatalf("first Enable() error: %v", err)
	}

	defer m.Disable()

	// Second Enable should be a no-op
	if err := m.Enable(); err != nil {
		t.Fatalf("second Enable() error: %v", err)
	}

	if !m.IsRunning() {
		t.Fatal("expected IsRunning() to be true")
	}
}

func TestCommsManager_DisableIdempotent(t *testing.T) {
	m, _ := newTestManager()

	// Disable when not running — should not panic or block
	m.Disable()

	if m.IsRunning() {
		t.Fatal("expected IsRunning() to be false")
	}
}

func TestCommsManager_EnableAfterDisable(t *testing.T) {
	m, called := newTestManager()

	if err := m.Enable(); err != nil {
		t.Fatalf("Enable() error: %v", err)
	}

	m.Disable()

	called.Store(false)

	// Re-enable
	if err := m.Enable(); err != nil {
		t.Fatalf("re-Enable() error: %v", err)
	}

	time.Sleep(20 * time.Millisecond)

	if !called.Load() {
		t.Fatal("expected start function to be called on re-enable")
	}

	if !m.IsRunning() {
		t.Fatal("expected IsRunning() to be true after re-enable")
	}

	m.Disable()
}

func TestCommsManager_DisableEnablePicksUpConfigChange(t *testing.T) {
	// Set up a real Config backed by a temp YAML file so PersistCommsConfig works.
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yml")

	err := os.WriteFile(cfgPath, []byte("comms:\n  enable: true\n  controlSource: openvlm\n"), 0644)
	require.NoError(t, err)

	v := viper.New()
	v.SetConfigFile(cfgPath)
	require.NoError(t, v.ReadInConfig())

	cfg := config.NewWithoutWatch(v)

	// Track the CommsConfig received by startFn on each Enable() call.
	var lastControlSource atomic.Value

	m := NewCommsManager(cfg, zerolog.Nop(), nil)
	m.startFn = func(cc *CommsConfig) startFunc {
		return func(ctx context.Context) error {
			lastControlSource.Store(cc.ControlSource)
			<-ctx.Done()

			return nil
		}
	}

	// First Enable — should read "openvlm" from config.
	require.NoError(t, m.Enable())
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, "openvlm", lastControlSource.Load())

	// Disable, change config, re-enable.
	m.Disable()

	require.NoError(t, cfg.PersistCommsConfig(true, "web", nil))

	require.NoError(t, m.Enable())
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, "web", lastControlSource.Load())

	m.Disable()
}

func TestCommsManager_StartError(t *testing.T) {
	errBoom := errors.New("boom")

	m := &CommsManager{
		logger:  zerolog.Nop(),
		buildFn: func() *CommsConfig { return &CommsConfig{} },
		startFn: func(_ *CommsConfig) startFunc {
			return func(_ context.Context) error {
				return errBoom
			}
		},
	}

	// Enable should succeed (error is async in goroutine)
	if err := m.Enable(); err != nil {
		t.Fatalf("Enable() error: %v", err)
	}

	// Wait for the goroutine to finish
	time.Sleep(50 * time.Millisecond)

	// The done channel should be closed since start returned
	m.Disable()

	if m.IsRunning() {
		t.Fatal("expected IsRunning() to be false after Disable")
	}
}

// newStateManager returns a manager with comms turned on in its config file, and its log.
// start is what comms does while it runs.
func newStateManager(t *testing.T, controlSource string, start startFunc) (*CommsManager, *bytes.Buffer) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte("comms:\n  enable: true\n  controlSource: "+controlSource+"\n"), 0o600))

	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())

	var log bytes.Buffer // read it only while no run can write to it

	m := NewCommsManager(config.NewWithoutWatch(v), zerolog.New(zerolog.SyncWriter(&log)), nil)
	m.startFn = func(*CommsConfig) startFunc { return start }

	t.Cleanup(m.Disable)

	return m, &log
}

// The answer has to come at once, also while comms stops, because a radio device waits for it.
func TestCommsManager_State(t *testing.T) {
	untilStopped := func(ctx context.Context) error {
		<-ctx.Done()

		return nil
	}

	for name, tt := range map[string]struct {
		on   bool // the setting that is saved before comms stops
		want State
	}{
		"restarted":  {true, StateOn},
		"turned off": {false, StateOff},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				m        *CommsManager
				stopping State
			)

			m, _ = newStateManager(t, "openvlm", func(ctx context.Context) error {
				<-ctx.Done()

				stopping = m.State()

				return nil
			})
			assert.Equal(t, StateOff, m.State(), "not enabled yet")

			require.NoError(t, m.Enable())
			assert.Equal(t, StateOn, m.State())

			require.NoError(t, m.cfg.PersistCommsConfig(tt.on, "openvlm", nil))
			m.Disable()
			assert.Equal(t, tt.want, stopping, "while the old one stops")
			assert.Equal(t, tt.want, m.State(), "once it has stopped")

			// Turned on again, or only in the file, which does not start comms.
			require.NoError(t, m.cfg.PersistCommsConfig(true, "openvlm", nil))
			assert.Equal(t, tt.want, m.State(), "before the new one starts")

			require.NoError(t, m.Enable())
			assert.Equal(t, StateOn, m.State())
		})
	}

	// How comms can fail. The log has to say why, because the device is told to look there.
	failures := map[string]struct {
		source string
		start  startFunc
		log    string
	}{
		"it could not start":     {"openvlm", func(context.Context) error { return errors.New("no network") }, "no network"},
		"it ended by itself":     {"openvlm", func(context.Context) error { return nil }, "ended by itself"},
		"its settings are wrong": {source: "unsupported-source"}, // whoever calls Enable logs that
	}
	for name, tt := range failures {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, log := newStateManager(t, tt.source, tt.start)

				err := m.Enable()
				assert.Equal(t, tt.start == nil, err != nil, "%v", err)
				synctest.Wait()
				assert.Equal(t, StateFailed, m.State())
				assert.Contains(t, log.String(), tt.log)

				// Somebody saves settings that are right.
				m.startFn = func(*CommsConfig) startFunc { return untilStopped }
				require.NoError(t, m.cfg.PersistCommsConfig(true, "openvlm", nil))
				m.Disable()
				assert.Equal(t, StateOn, m.State(), "before the new one starts")
				require.NoError(t, m.Enable())
				assert.Equal(t, StateOn, m.State())
			})
		})
	}

	t.Run("turned off after a failure", func(t *testing.T) {
		m, _ := newStateManager(t, "unsupported-source", nil)
		require.Error(t, m.Enable())

		require.NoError(t, m.cfg.PersistCommsConfig(false, "openvlm", nil))
		assert.Equal(t, StateOff, m.State())
		m.Disable()

		require.NoError(t, m.cfg.PersistCommsConfig(true, "openvlm", nil))
		assert.Equal(t, StateOff, m.State(), "the failure is over")
	})
}

// TestCommsManager_EnableRejectsUnknownControlSource verifies that Enable
// runs Validate() before starting the background goroutine, surfacing an
// invalid ControlSource as a synchronous error to the caller.
func TestCommsManager_EnableRejectsUnknownControlSource(t *testing.T) {
	var startCalled atomic.Bool

	m := &CommsManager{
		logger: zerolog.Nop(),
		buildFn: func() *CommsConfig {
			// A genuinely unregistered source must fail before startup.
			return &CommsConfig{ControlSource: "unsupported-source"}
		},
		startFn: func(_ *CommsConfig) startFunc {
			return func(_ context.Context) error {
				startCalled.Store(true)

				return nil
			}
		},
	}

	err := m.Enable()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown ControlSource")
	assert.False(t, m.IsRunning(), "manager must not be running after Validate failure")
	assert.False(t, startCalled.Load(), "start function must not be invoked when Validate fails")
}

func TestCommsManager_BuildConfigCarriesDSCP(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want int
	}{
		{
			name: "default EF when key absent",
			yaml: "comms:\n  enable: true\n",
			want: config.DefaultCommsDSCP,
		},
		{
			name: "explicit zero survives to comms config",
			yaml: "comms:\n  enable: true\n  dscp: 0\n",
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := viper.New()
			v.SetConfigType("yaml")
			require.NoError(t, v.ReadConfig(strings.NewReader(tt.yaml)))

			m := NewCommsManager(config.NewWithoutWatch(v), zerolog.Nop(), nil)

			cc := m.buildFn()
			assert.Equal(t, tt.want, cc.DSCP)

			// The operator's `dscp: 0` kill switch must survive
			// applyDefaults: absent-vs-zero is resolved at the config
			// layer only, never re-defaulted here.
			cc.applyDefaults()
			assert.Equal(t, tt.want, cc.DSCP)
		})
	}
}

func TestMixerStartupUpdate_Unconfigured_DefaultsAGCOff(t *testing.T) {
	v := viper.New()
	cfg := config.NewWithoutWatch(v)

	u := mixerStartupUpdate(cfg)
	require.NotNil(t, u.SpeakerPct,
		"unset speakerVolume applies the 100% policy default so playback level does not depend on the EEPROM vintage")
	assert.Equal(t, config.DefaultCommsAudioSpeakerVolume, *u.SpeakerPct)
	require.NotNil(t, u.MicPct,
		"unset micVolume applies the 100% policy default so capture level is deterministic at startup")
	assert.Equal(t, config.DefaultCommsAudioMicVolume, *u.MicPct)
	require.NotNil(t, u.AGC, "AGC defaults to disabled when comms.audio.agc is unset")
	assert.False(t, *u.AGC)
}

func TestMixerStartupUpdate_BuildsPartialUpdate(t *testing.T) {
	v := viper.New()
	v.Set("comms.audio.speakerVolume", 80)
	v.Set("comms.audio.agc", false)
	cfg := config.NewWithoutWatch(v)

	u := mixerStartupUpdate(cfg)
	require.NotNil(t, u.SpeakerPct)
	assert.Equal(t, 80, *u.SpeakerPct)
	require.NotNil(t, u.MicPct,
		"unset micVolume applies the 100% policy default so capture level is deterministic at startup")
	assert.Equal(t, config.DefaultCommsAudioMicVolume, *u.MicPct)
	require.NotNil(t, u.AGC)
	assert.False(t, *u.AGC)
}

func TestMixerStartupUpdate_ExplicitAGCOnIsPreserved(t *testing.T) {
	v := viper.New()
	v.Set("comms.audio.agc", true)
	cfg := config.NewWithoutWatch(v)

	u := mixerStartupUpdate(cfg)
	require.NotNil(t, u.AGC)
	assert.True(t, *u.AGC, "an operator's explicit agc: true must not be overridden by the off default")
}

// TestBuildCommsConfig_MixerStartupWiring verifies that the closure is
// always wired whenever a hardware mixer is present, even when comms.audio
// is unconfigured at build time — and that invoking it in that state still
// touches the hardware mixer, because the AGC off-by-default policy applies
// on every startup regardless of configuration.
func TestBuildCommsConfig_MixerStartupWiring(t *testing.T) {
	t.Setenv("ALSA_CARD", "0")

	var openerCalled bool

	unconfigured := config.NewWithoutWatch(viper.New())
	mixer := &alsa.Volume{
		Log: zerolog.Nop(),
		Open: func(uint) (alsa.Mixer, error) {
			openerCalled = true

			return nil, errors.New("no real card in test")
		},
	}
	m := NewCommsManager(unconfigured, zerolog.Nop(), mixer)

	closure := m.buildCommsConfig().AudioMixerStartup
	require.NotNil(t, closure, "closure must always be wired when a mixer is present")

	closure(nil)
	assert.True(t, openerCalled,
		"unconfigured daemon must still touch the mixer: AGC defaults to disabled")
}

// TestBuildCommsConfig_MixerStartupWiring_PicksUpLateConfig is the
// regression test for the build-time gate bug: the startup update must be
// derived from the config at invocation time, so a value persisted mid-run
// (e.g. via the CommsService audio-mixer RPCs, which call
// Config.PersistCommsAudio) reaches later recoveries such as a USB replug.
func TestBuildCommsConfig_MixerStartupWiring_PicksUpLateConfig(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yml")
	require.NoError(t, os.WriteFile(cfgPath, []byte("comms:\n  enable: true\n"), 0644))

	v := viper.New()
	v.SetConfigFile(cfgPath)
	require.NoError(t, v.ReadInConfig())

	cfg := config.NewWithoutWatch(v)

	// Built while comms.audio is unconfigured: the speaker carries the
	// 100% policy default until an operator persists a value.
	u := mixerStartupUpdate(cfg)
	require.NotNil(t, u.SpeakerPct)
	assert.Equal(t, config.DefaultCommsAudioSpeakerVolume, *u.SpeakerPct,
		"speaker defaults to 100% before one is persisted")

	// An operator persists a mixer value mid-run. This is the same
	// v.Set + reload sequence Config.PersistCommsAudio performs when the
	// CommsService handler applies an API-driven volume change.
	speaker := 80
	require.NoError(t, cfg.PersistCommsAudio(&speaker, nil, nil))

	// The same config handle, re-read at the next invocation, must now
	// carry the persisted value — the whole point of deriving the update
	// at invocation time instead of once at build time.
	u = mixerStartupUpdate(cfg)
	require.NotNil(t, u.SpeakerPct)
	assert.Equal(t, 80, *u.SpeakerPct)
}

func TestCommsManager_BuildConfigCarriesLinkProbeAndLiveSettings(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yml")

	yml := "comms:\n  enable: true\n  linkAlerts:\n    noPeersBlock: false\n    restoredAfterSeconds: 300\n"
	require.NoError(t, os.WriteFile(cfgPath, []byte(yml), 0644))

	v := viper.New()
	v.SetConfigFile(cfgPath)
	require.NoError(t, v.ReadInConfig())

	cfg := config.NewWithoutWatch(v)
	m := NewCommsManager(cfg, zerolog.Nop(), nil)

	assert.Nil(t, m.buildFn().LinkProbe.Counts, "no probe until SetLinkProbe, so comms starts without a watcher")

	var refreshes atomic.Int32

	m.SetLinkProbe(LinkProbe{
		Counts: func(time.Duration) (linkwatch.Counts, error) {
			return linkwatch.Counts{Neighbors: 4, Reachable: 9}, nil
		},
		Refresh: func() { refreshes.Add(1) },
	})

	cc := m.buildFn()

	require.NotNil(t, cc.LinkProbe.Counts)
	require.NotNil(t, cc.LinkProbe.Refresh)

	got, err := cc.LinkProbe.Counts(time.Second)
	require.NoError(t, err)
	assert.Equal(t, linkwatch.Counts{Neighbors: 4, Reachable: 9}, got, "the probe passed to SetLinkProbe")

	cc.LinkProbe.Refresh()
	assert.Equal(t, int32(1), refreshes.Load())

	require.NotNil(t, cc.LinkAlerts)
	assert.Equal(t, linkwatch.Settings{
		NoPeersBlock:  false,
		RestoredTone:  true,
		RestoredAfter: 300 * time.Second,
		PeerTimeout:   10 * time.Second,
	}, cc.LinkAlerts())

	block := true
	require.NoError(t, cfg.PersistCommsLinkAlerts(&block, nil, nil))

	assert.True(t, cc.LinkAlerts().NoPeersBlock,
		"the closure re-reads config at every call, so a persisted change applies without rebuilding")
}

func TestCommsManager_BuildConfigCarriesRoapi(t *testing.T) {
	m := newFileManager(t, "comms:\n  enable: true\n  roapi:\n    enable: true\n    talkgroup: 3\n    maxTalkSeconds: 120\n")
	cc := m.buildFn()

	assert.True(t, cc.RoapiEnable)
	assert.Equal(t, 3, cc.RoapiTalkgroup)
	assert.Equal(t, 2*time.Minute, cc.RoapiMaxTalk)
	assert.Nil(t, cc.RoapiPrepare, "nothing to prepare until SetRoapiPrepare")

	require.NoError(t, cc.SaveRoapiTalkgroup(4))
	assert.Equal(t, 4, m.buildFn().RoapiTalkgroup)

	errPrepare := errors.New("prepare")

	m.SetRoapiPrepare(func() error { return errPrepare })
	assert.Equal(t, errPrepare, m.buildFn().RoapiPrepare())
}

// newFileManager returns a manager whose config is a real file. Nothing watches it.
func newFileManager(t *testing.T, yml string) *CommsManager {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(yml), 0o600))

	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())

	return NewCommsManager(config.NewWithoutWatch(v), zerolog.Nop(), nil)
}

// The talk group is saved in the file that the daemon watches. That neither restarts comms
// nor selects anything again, and the next start finds it.
func TestCommsManager_SavingTheTalkgroupChangesNothingElse(t *testing.T) {
	m := newFileManager(t, "meshNetInterface: lo\ncomms:\n  enable: true\n  controlSource: none\n  roapi:\n    enable: true\n")

	var starts, reloads atomic.Int32

	m.cfg.OnConfigChange(func(*config.Config) { reloads.Add(1) })

	running := make(chan struct{}, 2) // one for each start, and nobody has to wait for it
	m.startFn = func(cc *CommsConfig) startFunc {
		starts.Add(1)

		cc.McastPorts = receivingGroups()
		cc.gpioSelectorSupportedFn = func() bool {
			running <- struct{}{}

			return false
		}

		return cc.Start
	}

	require.NoError(t, m.Enable())
	t.Cleanup(m.Disable)
	<-running

	svc := Default()
	selections := make(chan talkgroup.Event, 8) // more than there can be

	svc.Rt.Events.Add(func(ev talkgroup.Event) { selections <- ev })

	require.NoError(t, svc.SelectTalkGroup(3, talkgroup.SourceRPC))
	require.Eventually(t, func() bool { return m.cfg.GetCommsRoapiTalkgroup() == 3 }, 5*time.Second, time.Millisecond)

	assert.Same(t, svc, Default(), "comms was restarted")
	assert.Equal(t, int32(1), starts.Load())
	assert.Zero(t, reloads.Load())

	m.Disable()
	assert.Len(t, selections, 1, "one selection, one event")

	data, err := os.ReadFile(m.cfg.GetConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(data), "talkgroup: 3")

	require.NoError(t, m.Enable())
	<-running
	assert.Equal(t, 3, Default().ActiveTalkGroup())
}
