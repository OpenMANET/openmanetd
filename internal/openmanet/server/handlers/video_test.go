package handlers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	"github.com/digineo/go-uci/v2"
	pb "github.com/openmanet/openmanetd/internal/api/openmanet/video/v1"
	"github.com/openmanet/openmanetd/internal/camera"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestSRTCallerURL(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"srt://node:8890?streamid=read:cam&latency=120000", "srt://node:8890?latency=120&streamid=read%3Acam"},
		{"srt://node:8890?mode=listener", ""},
		{"srt://node:0", ""},
		{"http://node:8890", ""},
	} {
		got, err := srtCallerURL(tc.url)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("srtCallerURL(%q) = %q, %v", tc.url, got, err)
		}
	}
}

func TestSaveVideoRejectsUnsupportedResolution(t *testing.T) {
	_, err := new(VideoService).UpdateVideoSettings(context.Background(), &pb.UpdateVideoSettingsRequest{Options: &pb.VideoOptions{Transport: "srt", HardwareAcceleration: true, Resolution: "4k"}})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.ErrorContains(t, err, "unsupported camera resolution")
}

func TestSaveVideoSettingsPushWithCameraCoTDisabled(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, videoConfig), []byte("config video 'playback'\n"), 0600))

	server := new(VideoService)

	for _, cot := range []*bool{proto.Bool(false), nil} {
		opts := &pb.VideoOptions{CameraCotEnabled: cot, Transport: "rtsp", HardwareAcceleration: true, Push: true, Destination: "srt://receiver:8890?streamid=publish:camera"}
		_, err := server.saveSettings(context.Background(), opts, dir, "/bin/true")
		require.NoError(t, err)

		tree := uci.NewTree(dir)
		require.NoError(t, tree.LoadConfig(videoConfig, false))
		require.False(t, camera.CoTEnabled(tree))
		require.Equal(t, "rtsp", option(tree, videoConfig, "playback", "transport", ""))
		require.Equal(t, "1", option(tree, videoConfig, "playback", "push_enabled", ""))
		require.Equal(t, opts.Destination, option(tree, videoConfig, "playback", "push_destination", ""))
	}
}

func TestAdaptiveSettingsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, videoConfig), []byte("config video 'playback'\n"), 0600))

	valid := &pb.AdaptiveOptions{Enabled: true, MinKbps: 125, MaxKbps: 1000}
	for _, tc := range []struct {
		value   *pb.AdaptiveOptions
		invalid bool
	}{{valid, false}, {&pb.AdaptiveOptions{MinKbps: 999, MaxKbps: 500}, true}, {nil, false}} {
		_, err := new(VideoService).saveSettings(context.Background(), &pb.VideoOptions{Transport: "srt", HardwareAcceleration: true, Adaptive: tc.value}, dir, "/bin/true")
		if tc.invalid {
			require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		} else {
			require.NoError(t, err)
		}

		require.True(t, proto.Equal(valid, adaptiveSettings(uci.NewTree(dir))))
	}
}

func TestCloseAfterMediaMTXRestart(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		missing    bool
	}{
		{"absent", `{"error":"path configuration not found"}`, true},
		{"upstream failure", `{"error":"backend unavailable"}`, false},
		{"malformed response", `not JSON`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := filepath.Join(t.TempDir(), "receipt")
			require.NoError(t, os.WriteFile(receipt, []byte("owner"), 0600))

			get := func(_ context.Context, method, path string, _ []byte) ([]byte, int, error) {
				require.Equal(t, "GET", method)
				require.Equal(t, "/v3/config/paths/get/srt-relay", path)

				return []byte(tc.body), 500, errors.New("MediaMTX returned 500")
			}

			err := closeVideoTransfer(t.Context(), "srt-relay", receipt, "/v3/config/paths/", get)
			if tc.missing {
				require.NoError(t, err)
				require.NoFileExists(t, receipt)
			} else {
				require.Error(t, err)
				require.FileExists(t, receipt)
			}
		})
	}
}
