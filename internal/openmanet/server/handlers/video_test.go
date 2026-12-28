package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/digineo/go-uci/v2"
	pb "github.com/openmanet/openmanetd/internal/api/openmanet/video/v1"
	"github.com/openmanet/openmanetd/internal/camera"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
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

func Test1440pRequiresSoftware(t *testing.T) {
	require.NoError(t, validateCameraResolution("1440p", false))

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, videoConfig), []byte("config video 'playback'\n option resolution '1440p'\n"), 0600))

	for _, resolution := range []string{"1440p", ""} {
		opts := &pb.VideoOptions{Transport: "srt", HardwareAcceleration: true, Resolution: resolution}
		_, err := new(VideoService).saveSettings(context.Background(), opts, dir, "/bin/true")
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		require.ErrorContains(t, err, "1440p requires software")
	}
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

func TestCloseTransferChecksOwnershipBeforeDeleting(t *testing.T) {
	const config = `{"source":"publisher"}`
	for _, tc := range []struct {
		name        string
		receipt     string
		deleteFails bool
		want        connect.Code
		calls       []string
	}{
		{"no receipt", "", false, connect.CodeFailedPrecondition, nil},
		{"replaced path", "different", false, connect.CodeFailedPrecondition, []string{"GET"}},
		{"delete fails", fmt.Sprintf("%x", sha256.Sum256([]byte(config))), true, connect.CodeUnavailable, []string{"GET", "DELETE"}},
		{"owned path", fmt.Sprintf("%x", sha256.Sum256([]byte(config))), false, 0, []string{"GET", "DELETE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := filepath.Join(t.TempDir(), "receipt")
			if tc.receipt != "" {
				require.NoError(t, os.WriteFile(receipt, []byte(tc.receipt), 0600))
			}

			var calls []string

			request := func(_ context.Context, method, path string, _ []byte) ([]byte, int, error) {
				calls = append(calls, method)
				if method == "GET" {
					require.Equal(t, "/get/srt-ingest", path)

					return []byte(config), 200, nil
				}

				require.Equal(t, "/delete/srt-ingest", path)

				if tc.deleteFails {
					return nil, 503, errors.New("service unavailable")
				}

				return nil, 200, nil
			}
			err := closeVideoTransfer(t.Context(), "srt-ingest", receipt, "/", request)
			require.Equal(t, tc.calls, calls)

			if tc.want == 0 {
				require.NoError(t, err)
				require.NoFileExists(t, receipt)

				return
			}

			require.Equal(t, tc.want, connect.CodeOf(err))

			if tc.receipt != "" {
				data, err := os.ReadFile(receipt)
				require.NoError(t, err)
				require.Equal(t, tc.receipt, string(data))
			}
		})
	}
}

func TestSaveVideoReloadFailurePreservesCommittedSettings(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, videoConfig), []byte("config video 'playback'\n"), 0600))

	opts := &pb.VideoOptions{Transport: "srt", Latency: 120, HardwareAcceleration: true, Resolution: "1080p"}
	_, err := new(VideoService).saveSettings(t.Context(), opts, dir, "/bin/false")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorContains(t, err, "settings saved")

	tree := uci.NewTree(dir)
	require.Equal(t, "1080p", option(tree, videoConfig, "playback", "resolution", ""))
	require.Equal(t, "120", option(tree, videoConfig, "playback", "srt_latency_ms", ""))
}

func TestOpenVideoTransferRollsBackAnUnrecordedRelay(t *testing.T) {
	dir := t.TempDir()
	receipt := filepath.Join(dir, "missing", "receipt")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var calls []string

	request := func(ctx context.Context, method, path string, body []byte) ([]byte, int, error) {
		calls = append(calls, method+" "+path)
		switch method {
		case "POST":
			require.JSONEq(t, `{"source":"srt://radio:8890?latency=120","sourceOnDemand":true}`, string(body))
		case "GET":
			cancel()

			return []byte(`{"sourceOnDemand":true}`), 200, nil
		case "DELETE":
			require.NoError(t, ctx.Err(), "cleanup must finish even if the client has left")
		}

		return nil, 200, nil
	}
	op := &pb.ExecuteVideoTransferRequest{Kind: "relay", Source: "srt://radio:8890?latency=120000"}
	err := openVideoTransfer(ctx, op, "srt-relay", receipt, "/", request, nil)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	require.Equal(t, []string{"POST /add/srt-relay", "GET /get/srt-relay", "DELETE /delete/srt-relay"}, calls)
	require.NoFileExists(t, receipt)
}

func TestOpenVideoIngestRecordsOwnership(t *testing.T) {
	receipt := filepath.Join(t.TempDir(), "receipt")

	const config = `{"source":"publisher","overridePublisher":false}`

	request := func(_ context.Context, method, path string, body []byte) ([]byte, int, error) {
		if method == "POST" {
			require.Equal(t, "/add/srt-ingest", path)
			require.JSONEq(t, config, string(body))

			return nil, 200, nil
		}

		require.Equal(t, "GET", method)
		require.Equal(t, "/get/srt-ingest", path)

		return []byte(config), 200, nil
	}
	err := openVideoTransfer(t.Context(), &pb.ExecuteVideoTransferRequest{Kind: "ingest"}, "srt-ingest", receipt, "/", request, nil)
	require.NoError(t, err)
	data, err := os.ReadFile(receipt)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(config))), string(data))
}

func TestOpenVideoTransferStartsMediaMTXOnDemand(t *testing.T) {
	for _, kind := range []string{"ingest", "relay"} {
		t.Run(kind, func(t *testing.T) {
			receipt := filepath.Join(t.TempDir(), "receipt")
			name := "srt-" + kind
			attempts := 0

			var events []string

			request := func(_ context.Context, method, path string, body []byte) ([]byte, int, error) {
				events = append(events, method)
				if method == http.MethodGet {
					require.Equal(t, "/get/"+name, path)

					return []byte(`{"source":"publisher"}`), http.StatusOK, nil
				}

				require.Equal(t, "/add/"+name, path)

				if kind == "ingest" {
					require.JSONEq(t, `{"source":"publisher","overridePublisher":false}`, string(body))
				} else {
					require.JSONEq(t, `{"source":"srt://radio:8890","sourceOnDemand":true}`, string(body))
				}

				attempts++
				if attempts <= 2 {
					return nil, 0, fmt.Errorf("dial MediaMTX: %w", unix.ECONNREFUSED)
				}

				return nil, http.StatusOK, nil
			}
			start := func(context.Context) error {
				events = append(events, "start")

				return nil
			}

			op := &pb.ExecuteVideoTransferRequest{Kind: kind, Source: "srt://radio:8890"}
			require.NoError(t, openVideoTransfer(t.Context(), op, name, receipt, "/", request, start))
			require.Equal(t, []string{"POST", "start", "POST", "POST", "GET"}, events)
			require.FileExists(t, receipt)
		})
	}
}

func TestOpenVideoTransferReportsMediaMTXStartFailure(t *testing.T) {
	receipt := filepath.Join(t.TempDir(), "receipt")
	request := func(_ context.Context, method, path string, _ []byte) ([]byte, int, error) {
		require.Equal(t, http.MethodPost, method)
		require.Equal(t, "/add/srt-ingest", path)

		return nil, 0, unix.ECONNREFUSED
	}
	start := func(context.Context) error { return os.ErrNotExist }
	op := &pb.ExecuteVideoTransferRequest{Kind: "ingest"}
	err := openVideoTransfer(t.Context(), op, "srt-ingest", receipt, "/", request, start)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorContains(t, err, "could not start MediaMTX")
	require.NoFileExists(t, receipt)
}

func TestExecuteVideoTransferRejectsInvalidRelaySource(t *testing.T) {
	response, err := new(VideoService).ExecuteVideoTransfer(t.Context(), &pb.ExecuteVideoTransferRequest{
		Action: "open", Kind: "relay", Source: "http://radio:8890",
	})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.Nil(t, response)
}

func TestStartMediaMTX(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    string
		commands string
		wantErr  bool
	}{
		{name: "already running", state: "running", commands: "running\n"},
		{name: "stopped", state: "stopped", commands: "running\nstart\n"},
		{name: "start fails", state: "failed", commands: "running\nstart\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			service := filepath.Join(dir, "mediamtx")

			const script = `#!/bin/sh
printf '%s\n' "$1" >> "$0.calls"
case "$1:$MEDIAMTX_TEST_STATE" in
    running:running|start:stopped) exit 0 ;;
    *) exit 1 ;;
esac
`
			require.NoError(t, os.WriteFile(service, []byte(script), 0700))
			t.Setenv("MEDIAMTX_TEST_STATE", tc.state)

			err := mediaMTXStarter(service)(t.Context())
			require.Equal(t, tc.wantErr, err != nil, "MediaMTX startup returned %v", err)
			calls, err := os.ReadFile(service + ".calls")
			require.NoError(t, err)
			require.Equal(t, tc.commands, string(calls))
		})
	}
}

func TestAddVideoTransferPathStopsAtMediaMTXReadinessDeadline(t *testing.T) {
	for _, waitingOn := range []string{"request", "retry interval"} {
		t.Run(waitingOn, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := false
				request := func(ctx context.Context, _, _ string, _ []byte) ([]byte, int, error) {
					if started && waitingOn == "request" {
						<-ctx.Done()

						return nil, 0, ctx.Err()
					}

					return nil, 0, unix.ECONNREFUSED
				}
				start := func(context.Context) error {
					require.False(t, started, "start MediaMTX once per request")
					started = true

					return nil
				}

				before := time.Now()
				err := addVideoTransferPath(t.Context(), "/add/srt-ingest", nil, request, start)
				require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
				require.ErrorContains(t, err, "MediaMTX API did not become ready")
				require.Equal(t, 5*time.Second, time.Since(before))
			})
		})
	}
}

func TestOpenVideoTransferDoesNotRetryAfterPathRejection(t *testing.T) {
	for _, cold := range []bool{false, true} {
		t.Run(fmt.Sprintf("cold=%t", cold), func(t *testing.T) {
			receipt := filepath.Join(t.TempDir(), "receipt")

			var events []string

			request := func(_ context.Context, method, path string, _ []byte) ([]byte, int, error) {
				require.Equal(t, "/add/srt-ingest", path)

				events = append(events, method)
				if cold && len(events) == 1 {
					return nil, 0, unix.ECONNREFUSED
				}

				return nil, http.StatusConflict, errors.New("path already exists")
			}
			start := func(context.Context) error {
				events = append(events, "start")

				return nil
			}

			op := &pb.ExecuteVideoTransferRequest{Kind: "ingest"}
			err := openVideoTransfer(t.Context(), op, "srt-ingest", receipt, "/", request, start)
			require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			require.NoFileExists(t, receipt)

			if cold {
				require.Equal(t, []string{"POST", "start", "POST"}, events)
			} else {
				require.Equal(t, []string{"POST"}, events)
			}
		})
	}
}

func TestVideoStatusReportsOnlyFreshTelemetry(t *testing.T) {
	dir := t.TempDir()
	push, adaptive := filepath.Join(dir, "push"), filepath.Join(dir, "adaptive")
	request := func(_ context.Context, method, path string, _ []byte) ([]byte, int, error) {
		require.Equal(t, "GET", method)
		require.Equal(t, "/v3/srtconns/list", path)

		return []byte(`{"items":[{"id":"viewer","path":"camera","extraFromMediaMTX":42}]}`), 200, nil
	}

	for _, tc := range []struct {
		name  string
		age   time.Duration
		fresh bool
	}{{"recent", 0, true}, {"expired", time.Minute, false}} {
		t.Run(tc.name, func(t *testing.T) {
			stamp := time.Now().Add(-tc.age).Unix()
			for file, fields := range map[string]map[string]any{push: {"updated": stamp, "state": "Sending"}, adaptive: {"t": stamp, "kbps": 450}} {
				data, err := json.Marshal(fields)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(file, data, 0600))
			}

			status, err := readVideoStatus(t.Context(), request, push, adaptive)
			require.NoError(t, err)
			require.Len(t, status.Connections, 1)
			require.Equal(t, "viewer", status.Connections[0].Id)

			if tc.fresh {
				require.Equal(t, "Sending", status.GetPush().GetState())
				require.EqualValues(t, 450, status.GetAdaptive().GetKbps())
			} else {
				require.Nil(t, status.Push)
				require.Nil(t, status.Adaptive)
			}
		})
	}
}

func TestReadVideoSettingsUsesDefaultsAndConfiguredPorts(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "software-h264")
	defaults := readVideoSettings(uci.NewTree(dir), marker)

	require.Equal(t, "srt", defaults.Options.Transport)
	require.Equal(t, "current", defaults.Options.Resolution)
	require.True(t, defaults.Options.HardwareAcceleration)
	require.False(t, defaults.Options.Push)
	require.EqualValues(t, 125, defaults.Options.Adaptive.MinKbps)
	require.EqualValues(t, 1100, defaults.Options.Adaptive.MaxKbps)
	require.Equal(t, "rpicamera", defaults.CameraPath)
	require.Equal(t, "8890", defaults.SrtPort)
	require.Equal(t, "554", defaults.RtspPort)
	require.False(t, defaults.SoftwareAvailable)

	for name, data := range map[string]string{
		videoConfig:           "config video 'playback'\n option transport 'rtsp'\n option resolution '1440p'\n option hardware_acceleration '0'\n option push_enabled '1'\n option push_path 'onboard'\n option push_destination 'srt://radio:8890'\n option srt_latency_ms '120'\n",
		"mediamtx":            "config mediamtx\n option srt_address '[::]:9000'\n option rtsp_address 'bad-address'\n",
		"camera-onvif-server": "config camera 'rpicamera'\n option rtsp_name 'onboard'\n",
		"software-h264":       "",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0600))
	}

	configured := readVideoSettings(uci.NewTree(dir), marker)
	require.Equal(t, "rtsp", configured.Options.Transport)
	require.Equal(t, "1440p", configured.Options.Resolution)
	require.False(t, configured.Options.HardwareAcceleration)
	require.True(t, configured.Options.Push)
	require.Equal(t, "srt://radio:8890", configured.Options.Destination)
	require.Equal(t, "onboard", configured.Options.Path)
	require.EqualValues(t, 120, configured.Options.Latency)
	require.Equal(t, "onboard", configured.CameraPath)
	require.Equal(t, "9000", configured.SrtPort)
	require.Equal(t, "554", configured.RtspPort)
	require.True(t, configured.SoftwareAvailable)
}

func TestMediaMTXRequestPreservesErrorBodyAndDoesNotFollowRedirects(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusTemporaryRedirect, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			const (
				payload = `{"source":"publisher"}`
				reply   = `{"error":"path configuration not found"}`
			)

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/path", r.URL.Path)
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.JSONEq(t, payload, string(body))
				w.Header().Set("Location", "/must-not-follow")
				w.WriteHeader(status)
				_, err = io.WriteString(w, reply)
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)

			data, code, err := requestMediaMTX(t.Context(), http.MethodPost, server.URL+"/path", []byte(payload))
			require.Equal(t, status, code)
			require.JSONEq(t, reply, string(data))

			if status == http.StatusOK {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, "MediaMTX returned")
		})
	}
}

func TestMediaMTXRequestRejectsMalformedURLAndCanceledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, status, err := requestMediaMTX(ctx, http.MethodGet, "http://[::", nil)
	require.ErrorContains(t, err, "request MediaMTX")
	require.Zero(t, status)

	_, status, err = requestMediaMTX(ctx, http.MethodGet, "http://127.0.0.1", nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, status)
}

func TestVideoStatusRejectsInvalidMediaMTXStatistics(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		err  error
		want string
	}{
		{name: "request failure", err: errors.New("service unavailable"), want: "listener statistics unavailable"},
		{name: "malformed list", data: `{"items":{}}`, want: "listener statistics unavailable"},
		{name: "malformed connection", data: `{"items":[{"id":3}]}`, want: "invalid MediaMTX connection statistics"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := func(context.Context, string, string, []byte) ([]byte, int, error) {
				return []byte(tc.data), http.StatusOK, tc.err
			}
			status, err := readVideoStatus(t.Context(), request, "", "")
			require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, status)
		})
	}
}
