package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/digineo/go-uci/v2"
	pb "github.com/openmanet/openmanetd/internal/api/openmanet/video/v1"
	"github.com/openmanet/openmanetd/internal/camera"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"
)

const videoConfig = "openmanet_video"

var videoPath = regexp.MustCompile(`^[a-zA-Z0-9._~-]+(/[a-zA-Z0-9._~-]+)*$`)

// VideoService serializes changes to the local camera and MediaMTX transfer paths.
type VideoService struct{ mu sync.Mutex }

func videoFlag(enabled bool) string {
	if enabled {
		return "1"
	}

	return "0"
}

func adaptiveSettings(tree uci.Tree) *pb.AdaptiveOptions {
	minRate, _ := strconv.ParseInt(option(tree, videoConfig, "playback", "adaptive_min_kbps", "125"), 10, 32)
	maxRate, _ := strconv.ParseInt(option(tree, videoConfig, "playback", "adaptive_max_kbps", "1100"), 10, 32)

	return &pb.AdaptiveOptions{Enabled: option(tree, videoConfig, "playback", "adaptive_bitrate", "0") == "1", MinKbps: int32(minRate), MaxKbps: int32(maxRate)}
}

func option(tree uci.Tree, config, section, key, fallback string) string {
	values, _ := tree.Get(config, section, key)
	if len(values) != 0 && values[0] != "" {
		return values[0]
	}

	return fallback
}

func videoPort(tree uci.Tree, key, fallback string) string {
	addr := option(tree, "mediamtx", "@mediamtx[0]", key, ":"+fallback)

	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fallback
	}

	return port
}

func (*VideoService) GetVideoSettings(context.Context, *emptypb.Empty) (*pb.GetVideoSettingsResponse, error) {
	return readVideoSettings(uci.NewTree(uci.DefaultTreePath), "/usr/share/mediamtx/software-h264"), nil
}

func readVideoSettings(tree uci.Tree, softwareMarker string) *pb.GetVideoSettingsResponse {
	get := func(key, def string) string { return option(tree, videoConfig, "playback", key, def) }
	latency, _ := strconv.ParseInt(get("srt_latency_ms", "0"), 10, 32)
	advertise := camera.CoTEnabled(tree)
	_, softErr := os.Stat(softwareMarker)

	return &pb.GetVideoSettingsResponse{
		Options: &pb.VideoOptions{
			CameraCotEnabled:     &advertise,
			Adaptive:             adaptiveSettings(tree),
			Transport:            get("transport", "srt"),
			Resolution:           get("resolution", "current"),
			Latency:              int32(latency),
			HardwareAcceleration: get("hardware_acceleration", "1") != "0",
			Push:                 get("push_enabled", "0") == "1",
			Path:                 get("push_path", ""),
			Destination:          get("push_destination", ""),
		},
		CameraPath:        option(tree, "camera-onvif-server", "rpicamera", "rtsp_name", "rpicamera"),
		SrtPort:           videoPort(tree, "srt_address", "8890"),
		RtspPort:          videoPort(tree, "rtsp_address", "554"),
		SoftwareAvailable: softErr == nil,
	}
}

// srtCallerURL validates FFmpeg-style caller URLs and converts latency to the
// milliseconds used by MediaMTX's Go SRT library for on-demand sources.
func srtCallerURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "srt" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", errors.New("enter an SRT caller URL with a host and port")
	}

	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("invalid SRT port")
	}

	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || (q.Get("mode") != "" && q.Get("mode") != "caller") {
		return "", errors.New("invalid SRT caller options")
	}

	if q.Has("latency") {
		us, err := strconv.Atoi(q.Get("latency"))
		if err != nil || us < 1000 || us > 8000000 {
			return "", errors.New("uRL latency must be 1000–8000000 microseconds")
		}

		q.Set("latency", strconv.Itoa((us+999)/1000))
	}

	u.RawQuery = q.Encode()

	return u.String(), nil
}

func (s *VideoService) UpdateVideoSettings(ctx context.Context, req *pb.UpdateVideoSettingsRequest) (*pb.UpdateVideoSettingsResponse, error) {
	return s.saveSettings(ctx, req.GetOptions(), uci.DefaultTreePath, "/etc/init.d/mediamtx-srt-push")
}

func validateCameraResolution(resolution string, hardware bool) error {
	switch resolution {
	case "current", "720p", "1080p":
	case "1440p":
		if hardware {
			return errors.New("1440p requires software H.264 encoding")
		}
	default:
		return errors.New("unsupported camera resolution")
	}

	return nil
}

func (s *VideoService) saveSettings(ctx context.Context, v *pb.VideoOptions, configDir, pushService string) (*pb.UpdateVideoSettingsResponse, error) {
	if v == nil || (v.Transport != "srt" && v.Transport != "rtsp") || (v.Latency != 0 && (v.Latency < 20 || v.Latency > 8000)) || (v.Path != "" && !videoPath.MatchString(v.Path)) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid video settings"))
	}

	if v.Push || v.Destination != "" {
		if _, err := srtCallerURL(v.Destination); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tree := uci.NewTree(configDir)

	if !v.HardwareAcceleration {
		if _, err := os.Stat("/usr/share/mediamtx/software-h264"); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("software H.264 encoding is unavailable on this image"))
		}
	}

	values := map[string]string{"hardware_acceleration": videoFlag(v.HardwareAcceleration), "transport": v.Transport, "srt_latency_ms": strconv.Itoa(int(v.Latency)), "push_enabled": videoFlag(v.Push), "push_path": v.Path, "push_destination": v.Destination}
	if v.Resolution != "" {
		values["resolution"] = v.Resolution
	} else {
		// Older clients omit this field when changing other settings.
		v.Resolution = option(tree, videoConfig, "playback", "resolution", "current")
	}

	if err := validateCameraResolution(v.Resolution, v.HardwareAcceleration); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if v.Adaptive == nil {
		v.Adaptive = adaptiveSettings(tree)
	} else {
		if v.Adaptive.MinKbps < 1 || v.Adaptive.MaxKbps < v.Adaptive.MinKbps || v.Adaptive.MaxKbps > 100000 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("enter bitrate limits between 1 and 100000 kbit/s with minimum ≤ maximum"))
		}

		values["adaptive_bitrate"] = videoFlag(v.Adaptive.Enabled)
		values["adaptive_min_kbps"] = strconv.Itoa(int(v.Adaptive.MinKbps))
		values["adaptive_max_kbps"] = strconv.Itoa(int(v.Adaptive.MaxKbps))
	}

	if v.CameraCotEnabled == nil {
		// A client with the older settings schema can still save push options.
		advertise := camera.CoTEnabled(tree)
		v.CameraCotEnabled = &advertise
	} else {
		values["camera_cot_enabled"] = videoFlag(*v.CameraCotEnabled)
	}

	for key, value := range values {
		var err error
		if value == "" {
			// go-uci cannot parse an empty quoted option on the next load.
			err = tree.Del(videoConfig, "playback", key)
		} else {
			err = tree.SetType(videoConfig, "playback", key, uci.TypeOption, value)
		}

		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("video configuration unavailable. Check the MediaMTX package"))
		}
	}

	if err := tree.Commit(); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("could not save video settings"))
	}

	if err := exec.CommandContext(ctx, pushService, "reload").Run(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("settings saved. Could not reload the video services"))
	}

	return &pb.UpdateVideoSettingsResponse{Options: v}, nil
}

func mediaRequest(ctx context.Context, method, path string, body []byte) ([]byte, int, error) {
	tree := uci.NewTree(uci.DefaultTreePath)
	endpoint := "http://127.0.0.1:" + videoPort(tree, "api_address", "9997") + path

	return requestMediaMTX(ctx, method, endpoint, body)
}

func requestMediaMTX(ctx context.Context, method, endpoint string, body []byte) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("request MediaMTX: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	client := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("request MediaMTX: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read MediaMTX response: %w", err)
	}

	if resp.StatusCode != 200 {
		return data, resp.StatusCode, fmt.Errorf("MediaMTX returned %d", resp.StatusCode)
	}

	return data, resp.StatusCode, nil
}

func (*VideoService) GetVideoStatus(ctx context.Context, _ *emptypb.Empty) (*pb.GetVideoStatusResponse, error) {
	return readVideoStatus(ctx, mediaRequest, "/var/run/mediamtx-srt-push.json", "/var/run/openmanet-videorate.json")
}

type videoRequest func(context.Context, string, string, []byte) ([]byte, int, error)

func readVideoStatus(ctx context.Context, request videoRequest, pushFile, adaptiveFile string) (*pb.GetVideoStatusResponse, error) {
	data, _, err := request(ctx, http.MethodGet, "/v3/srtconns/list", nil)

	var list struct{ Items []json.RawMessage }
	if err != nil || json.Unmarshal(data, &list) != nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("MediaMTX listener statistics unavailable"))
	}

	response := new(pb.GetVideoStatusResponse)
	decoder := protojson.UnmarshalOptions{DiscardUnknown: true}

	for _, item := range list.Items {
		conn := new(pb.Connection)
		if err := decoder.Unmarshal(item, conn); err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("invalid MediaMTX connection statistics"))
		}

		response.Connections = append(response.Connections, conn)
	}

	if data, err := os.ReadFile(pushFile); err == nil {
		var stamp struct{ Updated int64 }

		push := new(pb.Connection)
		if json.Unmarshal(data, &stamp) == nil && time.Since(time.Unix(stamp.Updated, 0)) < 15*time.Second && decoder.Unmarshal(data, push) == nil {
			response.Push = push
		}
	}

	if data, err := os.ReadFile(adaptiveFile); err == nil {
		var stamp struct{ T float64 }

		adaptive := new(pb.AdaptiveStatus)
		if json.Unmarshal(data, &stamp) == nil && time.Since(time.Unix(int64(stamp.T), 0)) < 10*time.Second && decoder.Unmarshal(data, adaptive) == nil {
			response.Adaptive = adaptive
		}
	}

	return response, nil
}

func (s *VideoService) ExecuteVideoTransfer(ctx context.Context, op *pb.ExecuteVideoTransferRequest) (*pb.ExecuteVideoTransferResponse, error) {
	if (op.Kind != "ingest" && op.Kind != "relay") || (op.Action != "open" && op.Action != "close") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid transfer"))
	}

	name := "srt-" + op.Kind
	receipt := "/var/run/openmanet-video-" + op.Kind
	base := "/v3/config/paths/"

	s.mu.Lock()
	defer s.mu.Unlock()

	var err error
	if op.Action == "open" {
		err = openVideoTransfer(ctx, op, name, receipt, base, mediaRequest, mediaMTXStarter("/etc/init.d/mediamtx"))
	} else {
		err = closeVideoTransfer(ctx, name, receipt, base, mediaRequest)
	}

	if err != nil {
		return nil, err
	}

	return &pb.ExecuteVideoTransferResponse{Path: name}, nil
}

func mediaMTXStarter(service string) func(context.Context) error {
	return func(ctx context.Context) error {
		if exec.CommandContext(ctx, service, "running").Run() == nil {
			return nil
		}

		return exec.CommandContext(ctx, service, "start").Run()
	}
}

func addVideoTransferPath(ctx context.Context, path string, body []byte, request videoRequest, start func(context.Context) error) error {
	_, _, err := request(ctx, http.MethodPost, path, body)
	if !errors.Is(err, unix.ECONNREFUSED) {
		return err
	}

	// A refused connection never delivered the POST, so retrying it is safe.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if err := start(ctx); err != nil {
		return connect.NewError(connect.CodeUnavailable, errors.New("could not start MediaMTX. Check the MediaMTX package"))
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		_, _, err := request(ctx, http.MethodPost, path, body)
		if !errors.Is(err, unix.ECONNREFUSED) {
			if errors.Is(err, context.DeadlineExceeded) {
				return connect.NewError(connect.CodeUnavailable, errors.New("MediaMTX API did not become ready"))
			}

			return err
		}

		select {
		case <-ctx.Done():
			return connect.NewError(connect.CodeUnavailable, errors.New("MediaMTX API did not become ready"))
		case <-ticker.C:
		}
	}
}

func openVideoTransfer(ctx context.Context, op *pb.ExecuteVideoTransferRequest, name, receipt, base string, request videoRequest, start func(context.Context) error) error {
	path := map[string]any{"source": "publisher", "overridePublisher": false}

	if op.Kind == "relay" {
		source, err := srtCallerURL(op.Source)
		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err)
		}

		path = map[string]any{"source": source, "sourceOnDemand": true}
	}

	body, _ := json.Marshal(path)
	if err := addVideoTransferPath(ctx, base+"add/"+name, body, request, start); err != nil {
		if connect.CodeOf(err) == connect.CodeUnavailable {
			return err
		}

		return connect.NewError(connect.CodeFailedPrecondition, errors.New("could not open the transfer. Check whether the path already exists"))
	}

	conf, _, err := request(ctx, "GET", base+"get/"+name, nil)
	if err != nil || os.WriteFile(receipt, []byte(fmt.Sprintf("%x", sha256.Sum256(conf))), 0600) != nil {
		_, _, _ = request(context.WithoutCancel(ctx), "DELETE", base+"delete/"+name, nil)

		return connect.NewError(connect.CodeInternal, errors.New("could not record transfer ownership"))
	}

	return nil
}

// MediaMTX 1.4 reports a missing path as a JSON error with status 500.
func missingVideoPath(code int, body []byte) bool {
	if code == http.StatusNotFound {
		return true
	}

	var response struct{ Error string }

	return code == http.StatusInternalServerError && json.Unmarshal(body, &response) == nil && response.Error == "path configuration not found"
}

func closeVideoTransfer(ctx context.Context, name, receipt, base string, request videoRequest) error {
	stamp, err := os.ReadFile(receipt)
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("this UI has no open transfer at this path"))
	}

	conf, code, err := request(ctx, "GET", base+"get/"+name, nil)
	if !missingVideoPath(code, conf) {
		if err != nil || !strings.EqualFold(string(stamp), fmt.Sprintf("%x", sha256.Sum256(conf))) {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("transfer configuration changed or is unavailable"))
		}

		if _, _, err = request(ctx, "DELETE", base+"delete/"+name, nil); err != nil {
			return connect.NewError(connect.CodeUnavailable, errors.New("could not close transfer"))
		}
	}

	if err := os.Remove(receipt); err != nil {
		return connect.NewError(connect.CodeInternal, errors.New("could not clear transfer ownership"))
	}

	return nil
}
