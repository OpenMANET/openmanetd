//go:build integration

package openmanet

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
	_ "unsafe" // for go:linkname

	"connectrpc.com/connect"
	roapiv1 "github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1"
	"github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1/roapiv1connect"
	batmanadv "github.com/openmanet/openmanetd/internal/batman-adv"
	"github.com/openmanet/openmanetd/internal/testutil/roapidevice"
	"github.com/openmanet/openmanetd/internal/util/board"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// daemonConfig is the environment variable that makes TestStart the daemon. It holds the
// path of the config file.
const daemonConfig = "OPENMANETD_TEST_START"

// boardInfo is where the daemon asks for its board. The answer comes from a fixed path in
// /etc, and without a board that is known to have comms, Start does not turn comms on.
//
//go:linkname boardInfo github.com/openmanet/openmanetd/internal/util/board.newBoardConfigInfoFn
var boardInfo func() (*board.Board, error) //nolint:gochecknoglobals // belongs to the board package

// TestStart runs Start in a process of its own, because Start ends its process, and does
// with it what a radio device and the init system do. The ports, the database and the token
// are the test's own. Outside of its folder the daemon only empties /tmp/bat-hosts.
func TestStart(t *testing.T) {
	if path := os.Getenv(daemonConfig); path != "" {
		runDaemon(t, path)
	}

	// The names of the mesh nodes would be gone from a machine that uses them. An empty file
	// is what an earlier run leaves behind.
	if hosts, err := os.Stat(batmanadv.BatHostsFilePath); err == nil && hosts.Size() > 0 {
		t.Skipf("this machine has names of mesh nodes in %s, which the daemon would empty", batmanadv.BatHostsFilePath)
	}

	t.Run("no token by default", func(t *testing.T) { testStart(t, true, false) })
	t.Run("token required", func(t *testing.T) { testStart(t, true, true) })
	t.Run("token required, but login off", func(t *testing.T) { testStart(t, false, true) })
}

func testStart(t *testing.T, login, tokenSetting bool) {
	t.Helper()

	const enough = 5 * time.Second // for each step; an open stream would hold up the stop for 10 s

	tokenRequired := login && tokenSetting
	d := startDaemon(t, login, tokenSetting)

	ctx, cancel := context.WithTimeout(t.Context(), 6*enough)
	defer cancel()

	device := d.dial(ctx, t)
	defer device.Close()

	assert.EqualValues(t, 3, device.Ready().GetActiveTalkgroup())

	// The first device holds the only session, which a device learns once it is let in.
	want := connect.CodeResourceExhausted
	if tokenRequired {
		want = connect.CodeUnauthenticated
	}

	for name, token := range map[string]string{"no token": "", "wrong token": "wrong"} {
		_, err := roapidevice.Dial(ctx, d.url, token)
		assert.Equal(t, want, connect.CodeOf(err), name)
	}

	client := roapiv1connect.NewRoapiServiceClient(http.DefaultClient, d.url)
	_, err := client.GetRoapiStatus(ctx, &roapiv1.GetRoapiStatusRequest{})
	assert.Equal(t, login, connect.CodeOf(err) == connect.CodeUnauthenticated, "everything else takes the login: %v", err)

	require.NoError(t, d.process.Signal(syscall.SIGTERM))

	select {
	case <-device.Done():
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(device.Err()), "comms ends the session: %v", device.Err())
	case <-time.After(enough):
		t.Error("the session goes on")
	}

	select {
	case <-d.exited:
		assert.NoError(t, d.exit)
	case <-time.After(enough):
		t.Error("the daemon does not stop")
	}

	assert.Zero(t, d.busCalls.Load(), "the Bluetooth adapter belongs to somebody else")

	if tokenRequired {
		assert.False(t, strings.Contains(d.output.String(), d.token(t)), "the token is never logged")
	} else {
		assert.NoFileExists(t, filepath.Join(d.dir, "roapi.token"), "nobody needs one")
	}

	saved := viper.New()
	saved.SetConfigFile(filepath.Join(d.dir, "config.yml"))
	require.NoError(t, saved.ReadInConfig())
	assert.Equal(t, 3, saved.GetInt("comms.roapi.talkgroup"))
}

// runDaemon does what the command does, on a board with comms. It does not return.
func runDaemon(t *testing.T, path string) {
	t.Helper()

	// The compiler does not check a linkname. Without its counterpart, boardInfo is a
	// variable of its own, and empty.
	require.NotNil(t, boardInfo, "go:linkname of boardInfo leads nowhere: was newBoardConfigInfoFn in internal/util/board renamed?")

	boardInfo = func() (*board.Board, error) {
		return &board.Board{Model: board.Model{ID: board.BCM2711_MM6108_SPI}}, nil
	}

	viper.SetConfigFile(path)
	require.NoError(t, viper.ReadInConfig())

	Start(fstest.MapFS{"index.html": {}})
}

// daemon is a process that runs Start.
type daemon struct {
	process  *os.Process
	exited   chan struct{} // closed when the process is gone
	exit     error         // how it ended; only after exited
	dir      string
	url      string // of the API
	output   lockedBuffer
	busCalls atomic.Int32 // connections to the system's D-Bus, where the Bluetooth adapter is

	tokenRequired bool
}

func startDaemon(t *testing.T, login, tokenSetting bool) *daemon {
	t.Helper()

	d := &daemon{dir: t.TempDir(), exited: make(chan struct{}), tokenRequired: login && tokenSetting}
	addresses := freeAddresses(t, 3)
	d.url = "http://" + addresses[0]

	lock := "" // the key is missing, as on a new node
	if tokenSetting {
		lock = "    requireToken: true\n"
	}

	path := filepath.Join(d.dir, "config.yml")
	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, `
meshNetInterface: lo
dbFile: %s
openmanetAPIAddress: %s
openmanetCommsAPIAddress: %s
openmanetFrontendHostPort: %s
frontend:
  tlsHostPort: %s
alfred:
  enable: false
auth:
  enable: %t
terminal:
  enable: false
bluetooth:
  managed: false
comms:
  enable: true
  controlSource: none
  roapi:
    enable: true
%s`, filepath.Join(d.dir, "openmanet.db"), addresses[0], d.url, addresses[1], addresses[2], login, lock), 0o600))

	bus := d.listenOnBus(t)
	program, err := os.Executable()
	require.NoError(t, err)

	command := exec.CommandContext(t.Context(), program, "-test.run=^TestStart$")

	command.Env = append(os.Environ(), daemonConfig+"="+path, "DBUS_SYSTEM_BUS_ADDRESS=unix:path="+bus)
	command.Stdout, command.Stderr = &d.output, &d.output
	require.NoError(t, command.Start())

	d.process = command.Process

	go func() {
		defer close(d.exited)

		d.exit = command.Wait()
	}()

	t.Cleanup(func() {
		_ = d.process.Kill() // it is gone already unless the test failed
		<-d.exited

		if t.Failed() {
			t.Log(strings.ReplaceAll(d.output.String(), d.token(t), "(the token)"))
		}
	})

	return d
}

// listenOnBus returns the path of a system bus that hangs up at once.
func (d *daemon) listenOnBus(t *testing.T) string {
	t.Helper()

	path := filepath.Join(d.dir, "bus")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	require.NoError(t, err)

	closed := make(chan struct{})

	go func() {
		defer close(closed)

		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			d.busCalls.Add(1)

			_ = conn.Close() // nothing was sent
		}
	}()

	t.Cleanup(func() {
		_ = listener.Close()

		<-closed
	})

	return path
}

// token returns the radio device's token from its file, or something that is no token.
func (d *daemon) token(t *testing.T) string {
	t.Helper()

	token, err := os.ReadFile(filepath.Join(d.dir, "roapi.token"))
	if err != nil || len(token) == 0 {
		return "no token yet"
	}

	return strings.TrimSpace(string(token))
}

// dial connects a radio device as soon as the daemon lets it, and selects talk group 3. The
// device sends the token if there is one.
func (d *daemon) dial(ctx context.Context, t *testing.T) *roapidevice.Device {
	t.Helper()

	for {
		var token string
		if d.tokenRequired {
			token = d.token(t)
		}

		device, err := roapidevice.Dial(ctx, d.url, token, roapidevice.WithTalkgroup(3))
		if err == nil {
			return device
		}

		select {
		case <-time.After(50 * time.Millisecond):
		case <-d.exited:
			require.Fail(t, "the daemon ended", "%v", d.exit)
		case <-ctx.Done():
			require.Fail(t, "the device was never let in", "%v", err)
		}
	}
}

// freeAddresses returns addresses for the daemon's servers. Nobody else is likely to take
// them before the daemon does.
func freeAddresses(t *testing.T, count int) []string {
	t.Helper()

	addresses := make([]string, 0, count)

	for range count {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)

		defer listener.Close() // only now, so that each address is another one

		addresses = append(addresses, listener.Addr().String())
	}

	return addresses
}

// lockedBuffer collects the output of a process while the test may read it.
type lockedBuffer struct {
	mu   sync.Mutex // protects text
	text bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.text.Write(p) // a buffer takes every write

	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.text.String()
}
