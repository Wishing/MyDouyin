package webclient

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Hongguo serves only HEVC, and Edge and Chrome decode HEVC only where the
// graphics hardware does: the HEVC Video Extension adds no software decoder
// for them, so such a browser plays the sound with no picture (#944). The
// gateway can then re-encode the stream to H.264 with the NAS's ffmpeg.
const (
	transcodeEnv   = "MYDOUYIN_WEB_TRANSCODE_H264"
	transcodeHWEnv = "MYDOUYIN_WEB_TRANSCODE_HW"
	vaapiDeviceEnv = "MYDOUYIN_WEB_VAAPI_DEVICE"
)

// transcodeState is what /session tells the browser: whether it may switch
// an HEVC stream to /transcode, always does, or why it cannot.
type transcodeState string

const (
	transcodeOff     transcodeState = "off"
	transcodeAuto    transcodeState = "auto"  // only when the browser shows no picture
	transcodeForce   transcodeState = "force" // every HEVC stream
	transcodeMissing transcodeState = "no-ffmpeg"
)

const (
	// transcodeSlots bounds concurrent ffmpeg processes; one software x264
	// encode at 720p takes most of a small NAS CPU.
	transcodeSlots = 2
	// transcodeQueueWait lets a new episode take the slot its predecessor's
	// closing connection frees.
	transcodeQueueWait = 3 * time.Second
	// vaapiProbeTimeout bounds the startup probe for a usable VA-API encoder.
	vaapiProbeTimeout = 3 * time.Second
)

type transcoder struct {
	state       transcodeState
	ffmpeg      string
	vaapiDevice string
	media       *url.URL
	slots       chan struct{}
}

func newTranscoder(media *url.URL) *transcoder {
	t := &transcoder{media: media, slots: make(chan struct{}, transcodeSlots)}
	raw := os.Getenv(transcodeEnv)
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto", "1", "true", "on", "yes":
		t.state = transcodeAuto
	case "force", "always":
		t.state = transcodeForce
	case "0", "false", "off", "no":
		t.state = transcodeOff
	default:
		log.Printf("%s=%q 无效，可选 auto、force、off；已关闭 H.264 转码", transcodeEnv, raw)
		t.state = transcodeOff
	}
	if t.state == transcodeOff {
		return t
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		if raw != "" {
			log.Printf("%s=%s 需要 ffmpeg，但 PATH 中找不到，浏览器解不了 HEVC 时将无法转码", transcodeEnv, raw)
		}
		t.state = transcodeMissing
		return t
	}
	t.ffmpeg = ffmpeg
	hwRaw := os.Getenv(transcodeHWEnv)
	switch strings.ToLower(strings.TrimSpace(hwRaw)) {
	case "", "auto":
		t.vaapiDevice = detectVAAPIDevice(ffmpeg, false)
	case "vaapi":
		t.vaapiDevice = detectVAAPIDevice(ffmpeg, true)
	case "0", "false", "off", "no", "none", "software":
		// Explicitly disabled; use software libx264.
	default:
		log.Printf("%s=%q 无效，可选 auto、vaapi、off；已回退至软件转码", transcodeHWEnv, hwRaw)
	}
	return t
}

func detectVAAPIDevice(ffmpeg string, explicitMode bool) string {
	var candidates []string
	if envDev := strings.TrimSpace(os.Getenv(vaapiDeviceEnv)); envDev != "" {
		candidates = []string{envDev}
	} else {
		candidates, _ = filepath.Glob("/dev/dri/renderD*")
		sort.Strings(candidates)
	}
	if len(candidates) == 0 {
		if explicitMode {
			log.Printf("未找到 VA-API 渲染设备（/dev/dri/renderD*），已回退至软件转码")
		}
		return ""
	}
	var lastErr string
	for _, dev := range candidates {
		f, err := os.OpenFile(dev, os.O_RDWR, 0)
		if err != nil {
			lastErr = dev + ": " + err.Error() + "（请检查容器 group_add 与设备权限）"
			continue
		}
		_ = f.Close()
		if errMsg := probeVAAPI(ffmpeg, dev); errMsg != "" {
			lastErr = dev + ": " + errMsg
			continue
		}
		log.Printf("H.264 转码已启用 VA-API 硬件加速（%s）", dev)
		return dev
	}
	log.Printf("VA-API 硬件加速探测失败，已回退至软件转码：%s", lastErr)
	return ""
}

func probeVAAPI(ffmpeg, dev string) string {
	ctx, cancel := context.WithTimeout(context.Background(), vaapiProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg,
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-init_hw_device", "vaapi=va:"+dev,
		"-filter_hw_device", "va",
		"-f", "lavfi", "-i", "color=c=black:s=128x128:d=0.1:r=10",
		"-vf", "format=nv12,hwupload",
		"-c:v", "h264_vaapi", "-frames:v", "1",
		"-f", "null", "-")
	var stderr tail
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return err.Error() + " " + msg
		}
		return err.Error()
	}
	return ""
}

func softwareArgs(src string) []string {
	return []string{
		"-nostdin", "-hide_banner", "-loglevel", "error",
		// The HLS demuxer follows the playlists core wrote; allow nothing but
		// plain HTTP to reach it, so no file:, pipe: or other protocols.
		"-protocol_whitelist", "http,tcp",
		"-i", src,
		"-map", "0:v:0", "-map", "0:a:0?",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p",
		"-vf", "scale=w='min(iw,1280)':h='min(ih,1280)':force_original_aspect_ratio=decrease:force_divisible_by=2",
		// A fragment closes at each keyframe; every 2 s starts playback soon.
		"-force_key_frames", "expr:gte(t,n_forced*2)",
		"-c:a", "aac", "-b:a", "128k",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4", "pipe:1",
	}
}

func vaapiArgs(src, dev string) []string {
	return []string{
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "http,tcp",
		"-hwaccel", "vaapi", "-hwaccel_device", dev, "-hwaccel_output_format", "vaapi",
		"-i", src,
		"-map", "0:v:0", "-map", "0:a:0?",
		"-vf", "scale_vaapi=w='min(iw,1280)':h='min(ih,1280)':force_original_aspect_ratio=decrease:force_divisible_by=2:format=nv12",
		"-c:v", "h264_vaapi", "-qp", "23",
		"-force_key_frames", "expr:gte(t,n_forced*2)",
		"-c:a", "aac", "-b:a", "128k",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4", "pipe:1",
	}
}

func (t *transcoder) runFFmpeg(ctx context.Context, w http.ResponseWriter, src string, args []string) (bool, string, error) {
	cmd := exec.CommandContext(ctx, t.ffmpeg, args...)
	cmd.WaitDelay = 2 * time.Second
	out := &streamWriter{w: w}
	var stderr tail
	cmd.Stdout, cmd.Stderr = out, &stderr
	err := cmd.Run()
	// ffmpeg names its input in errors; the signed query must stay out of logs.
	msg := strings.ReplaceAll(strings.TrimSpace(stderr.String()), src, "<source>")
	return out.wrote, msg, err
}

// source maps the browser's /media/ URL of a stream to core's media server.
// Nothing else is reachable: the browser can already fetch this URL through
// the /media/ proxy, so ffmpeg gains no host the browser lacks.
func (t *transcoder) source(raw string) (string, bool) {
	v, err := url.Parse(raw)
	if err != nil || v.Scheme != "" || v.Host != "" || v.User != nil || v.Opaque != "" ||
		!strings.HasPrefix(v.Path, "/media/") || path.Clean(v.Path) != v.Path {
		return "", false
	}
	u := *t.media
	u.Path = strings.TrimSuffix(u.Path, "/") + strings.TrimPrefix(v.Path, "/media")
	u.RawPath, u.RawQuery, u.Fragment = "", v.RawQuery, ""
	return u.String(), true
}

func (t *transcoder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch t.state {
	case transcodeOff:
		http.Error(w, "未开启 H.264 转码（"+transcodeEnv+"=off）", http.StatusNotFound)
		return
	case transcodeMissing:
		http.Error(w, "NAS 上没有 ffmpeg，无法转码为 H.264", http.StatusNotImplemented)
		return
	}
	src, ok := t.source(r.URL.Query().Get("src"))
	if !ok {
		http.Error(w, "只能转码本服务的媒体地址", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	wait := time.NewTimer(transcodeQueueWait)
	defer wait.Stop()
	select {
	case t.slots <- struct{}{}:
		defer func() { <-t.slots }()
	case <-wait.C:
		http.Error(w, "转码路数已满，请关闭其他正在播放的页面后重试", http.StatusServiceUnavailable)
		return
	case <-ctx.Done():
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	var (
		wrote bool
		msg   string
		err   error
	)
	if t.vaapiDevice != "" {
		wrote, msg, err = t.runFFmpeg(ctx, w, src, vaapiArgs(src, t.vaapiDevice))
		if err != nil && ctx.Err() == nil && !wrote {
			log.Printf("VA-API 转码失败，已回退至软件转码：%v %s", err, msg)
			wrote, msg, err = t.runFFmpeg(ctx, w, src, softwareArgs(src))
		}
	} else {
		wrote, msg, err = t.runFFmpeg(ctx, w, src, softwareArgs(src))
	}
	if err == nil || ctx.Err() != nil {
		return
	}
	log.Printf("H.264 转码失败：%v %s", err, msg)
	if !wrote {
		w.Header().Del("Content-Type")
		http.Error(w, "H.264 转码失败", http.StatusBadGateway)
	}
}

// streamWriter sends each chunk of ffmpeg's output on as it is produced.
// Run returns only after exec's copying goroutine stops writing to it.
type streamWriter struct {
	w     http.ResponseWriter
	wrote bool
}

func (s *streamWriter) Write(p []byte) (int, error) {
	s.wrote = true
	n, err := s.w.Write(p)
	if err == nil {
		err = http.NewResponseController(s.w).Flush()
	}
	return n, err
}

// tail keeps the end of ffmpeg's error output.
type tail struct{ bytes.Buffer }

func (t *tail) Write(p []byte) (int, error) {
	const keep = 2048
	t.Buffer.Write(p)
	if extra := t.Len() - keep; extra > 0 {
		t.Next(extra)
	}
	return len(p), nil
}
