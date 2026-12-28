package handlers

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Comms can stop between the start of the session and the choice of the talk group. The
// device has to come back then, and must not blame its settings.
func TestSelectError(t *testing.T) {
	for want, reason := range map[connect.Code]error{
		connect.CodeUnavailable:     comms.ErrNotRunning,
		connect.CodeInvalidArgument: errors.New("talk group 31 is not provisioned"),
	} {
		var err *connect.Error

		require.ErrorAs(t, selectError(reason), &err)
		assert.Equal(t, want, err.Code())

		if want == connect.CodeInvalidArgument {
			assert.ErrorIs(t, err, reason)
		}
	}
}
