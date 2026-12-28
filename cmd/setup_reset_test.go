package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setup-reset re-opens the wizard with the log level of the config file, which
// it has to read before the Config takes over the global viper.
func TestRunSetupReset(t *testing.T) {
	// The command also clears a UCI flag, and a test must not do that to the
	// machine that it runs on.
	if _, err := os.Stat("/etc/config/luci"); err == nil {
		t.Skip("this machine has a UCI config of LuCI")
	}

	// The Config of the command watches the global viper until the process ends,
	// so a second run in the same process would race with it.
	if viper.ConfigFileUsed() != "" {
		t.Skip("runs once in a process")
	}

	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path,
		[]byte("logLevel: warn\nauth:\n  enable: true\nsetup:\n  complete: true\n"), 0o600))
	viper.SetConfigFile(path)
	require.NoError(t, viper.ReadInConfig())

	level := zerolog.GlobalLevel()

	t.Cleanup(func() { zerolog.SetGlobalLevel(level) })
	zerolog.SetGlobalLevel(zerolog.TraceLevel)

	var out, errOut bytes.Buffer

	command := &cobra.Command{}
	command.SetContext(t.Context())
	command.SetOut(&out)
	command.SetErr(&errOut)

	runSetupReset(command, nil)

	assert.Equal(t, zerolog.WarnLevel, zerolog.GlobalLevel())
	assert.Empty(t, errOut.String())
	assert.Contains(t, out.String(), "setup.complete=false, auth.enable=false")

	saved := viper.New()
	saved.SetConfigFile(path)
	require.NoError(t, saved.ReadInConfig())
	assert.False(t, saved.GetBool("auth.enable"))
	assert.False(t, saved.GetBool("setup.complete"))
}
