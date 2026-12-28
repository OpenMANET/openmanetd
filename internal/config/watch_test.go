package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openmanet/openmanetd/internal/util/logger"
	"github.com/rs/zerolog"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// savedYAML has no default among the settings that these tests look at, so a
// reload that found less than the whole file shows.
const savedYAML = `# the node's own settings
meshNetInterface: mesh-test
blos:
    # overlay
    enable: true
comms:
    enable: true
    controlSource: web # chosen by hand
    roapi:
        enable: true
        talkgroup: 2
        requireToken: true
    audio:
        speakerVolume: 40
        micVolume: 30
        agc: true
    linkAlerts:
        noPeersBlock: false
        restoredTone: false
        restoredAfterSeconds: 60
gnss:
    enable: true
    source: external
    sendAsExternalGNSSSource:
        sendAsNMEA: true
        sendAsCoT: true
        cotUID: node-1
setup:
    complete: true
auth:
    enable: true # keep the login
# the last line
`

// writeYAML puts a config file into a directory of its own and returns its path.
func writeYAML(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

// needsInotify skips a test that replaces a watched file. Nodes run Linux. With
// the kqueue of a Mac a replaced file counts as removed, and viper then stops.
func needsInotify(t *testing.T) {
	t.Helper()

	if runtime.GOOS != "linux" {
		t.Skip("viper follows a replaced file on Linux only")
	}
}

// newWatched returns a Config with its real watcher on the file at path.
func newWatched(t *testing.T, path string) *Config {
	t.Helper()
	needsInotify(t)

	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())

	return New(v)
}

// replaceByRename replaces the file at path the way many editors do.
func replaceByRename(t *testing.T, path, content string) {
	t.Helper()

	next := path + ".edited"
	require.NoError(t, os.WriteFile(next, []byte(content), 0o600)) //nolint:gosec // a path below t.TempDir
	require.NoError(t, os.Rename(next, path))
}

// reloadedWith returns a channel that is closed once a reload leaves cond true.
func reloadedWith(c *Config, cond func(*Config) bool) <-chan struct{} {
	var once sync.Once

	done := make(chan struct{})

	c.OnConfigChange(func(c *Config) {
		if cond(c) {
			once.Do(func() { close(done) })
		}
	})

	return done
}

func waitFor(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()

	select {
	case <-done:
	case <-time.After(20 * time.Second):
		require.FailNow(t, "timed out", "waiting for %s", what)
	}
}

// afterReloads returns a channel that is closed at the nth reload from now on.
// Every save is one rename, so one reload: after as many reloads as saves the
// watcher is done. To look for the last value is not enough, because a reload
// for an older save already reads the newest file.
func afterReloads(c *Config, n int) <-chan struct{} {
	done := make(chan struct{})
	reloads := 0 // only the watcher's goroutine calls back

	c.OnConfigChange(func(*Config) {
		if reloads++; reloads == n {
			close(done)
		}
	})

	return done
}

// settings returns every setting by its field name.
func settings(c *Config) map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()

	v := reflect.ValueOf(c).Elem()
	all := make(map[string]any, v.NumField())

	for i := range v.NumField() {
		if field := v.Type().Field(i); field.IsExported() {
			all[field.Name] = v.Field(i).Interface()
		}
	}

	return all
}

// Every save starts the watcher, so saves, reloads and getters always meet.
func TestNew_SavesReloadsAndGettersTogether(t *testing.T) {
	const rounds = 40

	c := newWatched(t, writeYAML(t, savedYAML))

	savers := []func(i int) error{
		func(i int) error { return c.PersistBLOSConfig(i%2 == 0) },
		func(i int) error { return c.PersistCommsConfig(i%2 == 0, "openvlm", nil) },
		func(i int) error { return c.PersistCommsRoapiTalkgroup(1 + i%3) },
		func(i int) error { return c.PersistCommsAudio(&i, &i, nil) },
		func(i int) error {
			on := i%2 == 0

			return c.PersistCommsLinkAlerts(&on, &on, nil)
		},
		func(i int) error { return c.PersistGNSSConfig(i%2 == 0, true, false, "node-2", "internal") },
		func(i int) error { return c.PersistSetupAndAuth(i%2 == 0, i%2 == 0) },
	}

	var saving, reading sync.WaitGroup

	stop := make(chan struct{})
	reloaded := afterReloads(c, len(savers)*rounds)

	for range 2 {
		reading.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = settings(c)
					_ = c.GetCommsRoapiTalkgroup()
					_ = c.GetConfigFilePath()
				}
			}
		})
	}

	for _, save := range savers {
		saving.Go(func() {
			for i := range rounds {
				assert.NoError(t, save(i))
			}
		})
	}

	saving.Wait()
	close(stop)
	reading.Wait()
	waitFor(t, reloaded, "a reload for every save")

	assert.Equal(t, settings(rereadConfig(t, c)), settings(c), "the file and the settings in memory differ")
}

// A reload that reads a file which is only half there takes every setting that
// is missing in it for unset, auth.enable among them.
func TestNew_NoReloadSeesDefaults(t *testing.T) {
	const saves = 600

	c := newWatched(t, writeYAML(t, savedYAML))

	// Only the talk group is saved, so the rest can only come from the file.
	want := settings(c)
	delete(want, "CommsRoapiTalkgroup")

	wrong := make(chan string, 1) // the first one is enough

	c.OnConfigChange(func(c *Config) {
		for name, got := range settings(c) {
			if value, ok := want[name]; ok && value != got {
				select {
				case wrong <- fmt.Sprintf("%s = %v, the file has %v", name, got, value):
				default:
				}
			}
		}
	})

	reloaded := afterReloads(c, saves)

	for i := range saves {
		require.NoError(t, c.PersistCommsRoapiTalkgroup(1+i%3))
	}

	select {
	case setting := <-wrong:
		require.FailNow(t, "a reload lost a setting", setting)
	case <-reloaded:
	case <-time.After(20 * time.Second):
		require.FailNow(t, "timed out", "waiting for a reload for every save")
	}

	assert.Empty(t, wrong)
}

func TestPersist_ReaderAlwaysFindsAWholeFile(t *testing.T) {
	c := setupTestConfigFromYAML(t, savedYAML)
	path := c.GetConfigFilePath()
	stop := make(chan struct{})

	var (
		reading    sync.WaitGroup
		reads, bad int
	)

	reading.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}

			data, err := os.ReadFile(path)
			reads++

			if err != nil || !strings.HasSuffix(string(data), "# the last line\n") {
				bad++
			}
		}
	})

	for i := range 300 {
		require.NoError(t, c.PersistCommsRoapiTalkgroup(1+i%3))
	}

	close(stop)
	reading.Wait()

	assert.Positive(t, reads)
	assert.Zero(t, bad, "%d of %d reads found no whole file", bad, reads)
}

// editedYAML returns savedYAML after a change by hand.
func editedYAML() string { return strings.Replace(savedYAML, "mesh-test", "by-hand", 1) }

func isEdited(c *Config) bool { return c.GetMeshNetInterface() == "by-hand" }

// The daemon keeps its settings in the global viper, and every browser that
// connects makes a logger, at any time.
func TestNew_LoggersMadeDuringSaves(t *testing.T) {
	needsInotify(t)

	// Not viper.Reset: it writes a variable that the watchers of other tests
	// may still read.
	viper.SetConfigFile(writeYAML(t, savedYAML))
	require.NoError(t, viper.ReadInConfig())

	const saves = 100

	c := New(nil)
	reloaded := afterReloads(c, saves)
	stop := make(chan struct{})

	var connecting sync.WaitGroup

	connecting.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_ = logger.GetLogger("websocket.client")
			}
		}
	})

	for i := range saves {
		require.NoError(t, c.PersistCommsRoapiTalkgroup(1+i%3))
	}

	close(stop)
	connecting.Wait()

	// The next round uses the global viper again, so nothing may be under way.
	waitFor(t, reloaded, "a reload for every save")
}

// A callback runs without a lock. It may even wait for somebody else's save, as
// stopping comms does.
func TestNew_CallbackMayReadAndSave(t *testing.T) {
	path := writeYAML(t, savedYAML)
	c := newWatched(t, path)

	var once sync.Once

	saved := make(chan error, 2)

	c.OnConfigChange(func(c *Config) {
		if !isEdited(c) {
			return
		}

		once.Do(func() {
			other := make(chan error)

			go func() { other <- c.PersistCommsRoapiTalkgroup(3) }()

			saved <- <-other

			saved <- c.PersistBLOSConfig(false)
		})
	})

	arrived := reloadedWith(c, func(c *Config) bool { return isEdited(c) && !c.GetEnableBLOS() })

	replaceByRename(t, path, editedYAML())
	waitFor(t, arrived, "the callback's own save")

	require.NoError(t, <-saved)
	require.NoError(t, <-saved)
	assert.Equal(t, 3, c.GetCommsRoapiTalkgroup())
	assert.Equal(t, settings(rereadConfig(t, c)), settings(c))
}

func TestNew_EditByHandArrives(t *testing.T) {
	tests := []struct {
		name string
		// start puts the file in place and returns the Config and a function
		// that makes the edit.
		start func(t *testing.T) (*Config, func())
	}{
		{"written in place", func(t *testing.T) (*Config, func()) {
			path := writeYAML(t, savedYAML)

			return newWatched(t, path), func() {
				require.NoError(t, os.WriteFile(path, []byte(editedYAML()), 0o600))
			}
		}},
		{"replaced by a rename", func(t *testing.T) (*Config, func()) {
			path := writeYAML(t, savedYAML)

			return newWatched(t, path), func() { replaceByRename(t, path, editedYAML()) }
		}},
		{"after a save", func(t *testing.T) (*Config, func()) {
			path := writeYAML(t, savedYAML)
			c := newWatched(t, path)
			require.NoError(t, c.PersistCommsRoapiTalkgroup(3))

			return c, func() {
				replaceByRename(t, path, strings.Replace(editedYAML(), "talkgroup: 2", "talkgroup: 3", 1))
			}
		}},
		{"found in a directory", func(t *testing.T) (*Config, func()) {
			path := writeYAML(t, savedYAML)

			// As cmd/root.go looks for it.
			v := viper.New()
			v.AddConfigPath(filepath.Dir(path))
			v.SetConfigType("yml")
			v.SetConfigName("config")
			require.NoError(t, v.ReadInConfig())

			return New(v), func() { replaceByRename(t, path, editedYAML()) }
		}},
		{"a symlink on the way changes", func(t *testing.T) (*Config, func()) {
			dir := t.TempDir()

			for version, content := range map[string]string{"v1": savedYAML, "v2": editedYAML()} {
				require.NoError(t, os.Mkdir(filepath.Join(dir, version), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, version, "config.yml"), []byte(content), 0o600))
			}

			require.NoError(t, os.Symlink("v1", filepath.Join(dir, "current")))
			require.NoError(t, os.Symlink("current/config.yml", filepath.Join(dir, "config.yml")))

			return newWatched(t, filepath.Join(dir, "config.yml")), func() {
				require.NoError(t, os.Symlink("v2", filepath.Join(dir, "next")))
				require.NoError(t, os.Rename(filepath.Join(dir, "next"), filepath.Join(dir, "current")))
			}
		}},
		{"the file is created later", func(t *testing.T) (*Config, func()) {
			path := filepath.Join(t.TempDir(), "config.yml")
			v := viper.New()
			v.SetConfigFile(path)

			return New(v), func() { replaceByRename(t, path, editedYAML()) }
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			needsInotify(t)

			c, edit := tt.start(t)
			arrived := reloadedWith(c, isEdited)

			edit()
			waitFor(t, arrived, "the edit")

			assert.Equal(t, settings(rereadConfig(t, c)), settings(c))
		})
	}
}

// The file is not all that the settings come from. cmd/root.go binds a flag and
// the environment, and a saved value outranks both.
func TestNew_ReloadKeepsFlagsEnvironmentAndSavedValues(t *testing.T) {
	needsInotify(t)

	// The names that viper asks for without a replacer.
	t.Setenv("DBFILE", "/from/the/environment.db")
	t.Setenv("BLOS.ENABLE", "true")

	cmd := &cobra.Command{}
	cmd.Flags().Bool("alfred", true, "")
	require.NoError(t, cmd.Flags().Set("alfred", "false"))

	path := writeYAML(t, savedYAML)
	v := viper.New()
	v.SetConfigFile(path)
	v.AutomaticEnv()
	require.NoError(t, v.BindPFlag("alfred.enable", cmd.Flags().Lookup("alfred")))
	require.NoError(t, v.ReadInConfig())

	c := New(v)
	require.NoError(t, c.PersistBLOSConfig(false))

	want := settings(c)
	require.Equal(t, "/from/the/environment.db", want["DBFile"])
	require.Equal(t, false, want["AlfredEnable"])
	require.Equal(t, false, want["BLOSEnable"])

	want["MeshNetInterface"] = "by-hand"
	arrived := reloadedWith(c, isEdited)

	replaceByRename(t, path, strings.Replace(editedYAML(), "# overlay\n    enable: true", "# overlay\n    enable: false", 1))
	waitFor(t, arrived, "the edit")

	assert.Equal(t, want, settings(c))
}

// lineWriter hands on every line that a logger writes.
type lineWriter chan string

func (w lineWriter) Write(p []byte) (int, error) {
	w <- string(p)

	return len(p), nil
}

func TestWatch_BadFileKeepsTheSettings(t *testing.T) {
	tests := []struct {
		name, want string
		replace    func(t *testing.T, path string)
	}{
		{"not YAML", "parsing config file", func(t *testing.T, path string) {
			replaceByRename(t, path, "blos: [")
		}},
		{"not readable", "reading config file", func(t *testing.T, path string) {
			skipAsRoot(t)

			next := path + ".next"
			require.NoError(t, os.WriteFile(next, []byte(editedYAML()), 0o200))
			require.NoError(t, os.Rename(next, path))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			needsInotify(t)

			c := setupTestConfigFromYAML(t, savedYAML)
			path := c.GetConfigFilePath()
			before := settings(c)
			seen := make(chan string, 10)

			c.OnConfigChange(func(c *Config) { seen <- c.GetMeshNetInterface() })

			lines := make(lineWriter, 10)
			c.watch(zerolog.New(lines))

			tt.replace(t, path)

			select {
			case line := <-lines:
				assert.Contains(t, line, tt.want)
			case <-time.After(20 * time.Second):
				require.FailNow(t, "nothing was logged")
			}

			assert.Equal(t, before, settings(c))

			// The watcher goes on, and the first callback is for the good file.
			replaceByRename(t, path, editedYAML())

			select {
			case got := <-seen:
				assert.Equal(t, "by-hand", got)
			case <-time.After(20 * time.Second):
				require.FailNow(t, "the good file did not arrive")
			}

			assert.Empty(t, lines)
		})
	}
}

// A directory that does not exist cannot be watched. That is no reason to stop.
func TestNew_DirectoryIsMissing(t *testing.T) {
	v := viper.New()
	v.SetConfigFile(filepath.Join(t.TempDir(), "absent", "config.yml"))

	assert.Equal(t, DefaultMeshNetInterface, New(v).GetMeshNetInterface())
}

// A file that is a mount is written in place, so a reload has to wait for it.
func TestReloadFile_WaitsForASave(t *testing.T) {
	c := setupTestConfigFromYAML(t, savedYAML)
	path := c.GetConfigFilePath()
	want := settings(c)

	c.persistMu.Lock()
	require.NoError(t, os.Truncate(path, 0))

	reloaded := make(chan error, 1)

	go func() { reloaded <- c.reloadFile(path) }()

	// Give a reload that does not wait the time to read the empty file.
	for range 10_000 {
		runtime.Gosched()
	}

	require.NoError(t, os.WriteFile(path, []byte(savedYAML), 0o600))
	c.persistMu.Unlock()

	require.NoError(t, <-reloaded)
	assert.Equal(t, want, settings(c))
}

// The disk of a node can be slow. A pipe is as slow as the test wants.
func TestGettersDoNotWaitForTheFile(t *testing.T) {
	tests := []struct {
		name string
		read func(c *Config, path string) error
	}{
		{"save", func(c *Config, _ string) error { return c.PersistCommsRoapiTalkgroup(3) }},
		{"reload", func(c *Config, path string) error { return c.reloadFile(path) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, savedYAML)
			path := c.GetConfigFilePath()
			require.NoError(t, os.Remove(path))
			require.NoError(t, unix.Mkfifo(path, 0o600))

			done := make(chan error, 1)

			go func() { done <- tt.read(c, path) }()

			// This returns once the other side has opened the pipe to read.
			pipe, err := os.OpenFile(path, os.O_WRONLY, 0)
			require.NoError(t, err)

			got := make(chan struct{})

			go func() {
				defer close(got)

				_ = settings(c)
				_ = c.GetConfigFilePath()
			}()

			waitFor(t, got, "a getter")

			_, err = pipe.WriteString(savedYAML)
			require.NoError(t, err)
			require.NoError(t, pipe.Close())
			require.NoError(t, <-done)
		})
	}
}

// The write takes even longer, because it waits for the disk. Until the new file
// is in place, the getters give the settings of the old one.
func TestGettersDoNotWaitForTheWrite(t *testing.T) {
	c := setupTestConfigFromYAML(t, savedYAML)
	before := settings(c)
	writing, goOn := make(chan struct{}), make(chan struct{})

	c.rename = func(from, to string) error {
		close(writing)
		<-goOn

		return os.Rename(from, to)
	}

	done := make(chan error, 1) // the test may end before the save

	go func() { done <- c.PersistCommsRoapiTalkgroup(3) }()

	waitFor(t, writing, "the write")

	got := make(chan map[string]any, 1) // the test may end before the getters

	go func() {
		_ = c.GetConfigFilePath()
		got <- settings(c)
	}()

	select {
	case during := <-got:
		assert.Equal(t, before, during)
	case <-time.After(20 * time.Second):
		assert.Fail(t, "the getters wait for the write")
	}

	close(goOn)
	require.NoError(t, <-done)
	assert.Equal(t, 3, c.GetCommsRoapiTalkgroup())
}

// Comms is on with "web" and off with "openvlm", never anything else, however
// saves and reloads meet. mu alone is enough to rely on that, for the settings
// and for the viper instance behind them.
func TestPersist_NobodySeesHalfAChange(t *testing.T) {
	c := setupTestConfigFromYAML(t, savedYAML)
	path := c.GetConfigFilePath()
	stop := make(chan struct{})

	var (
		others sync.WaitGroup
		half   int
	)

	until := func(do func()) {
		others.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					do()
				}
			}
		})
	}

	until(func() { assert.NoError(t, c.reloadFile(path)) })
	until(func() {
		c.mu.RLock()
		defer c.mu.RUnlock()

		if c.CommsEnable != (c.CommsControlSource == "web") ||
			c.v.GetBool("comms.enable") != (c.v.GetString("comms.controlSource") == "web") {
			half++
		}
	})

	for i := range 300 {
		if i%2 == 0 {
			require.NoError(t, c.PersistCommsConfig(false, "openvlm", nil))
		} else {
			require.NoError(t, c.PersistCommsConfig(true, "web", nil))
		}
	}

	close(stop)
	others.Wait()

	assert.Zero(t, half)
}
