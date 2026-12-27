package generate

import (
	"context"

	"github.com/stashapp/stash/pkg/ffmpeg"
	"github.com/stashapp/stash/pkg/ffmpeg/transcoder"
	"github.com/stashapp/stash/pkg/fsutil"
	"github.com/stashapp/stash/pkg/logger"
	"github.com/stashapp/stash/pkg/models"
)

const (
	markerPreviewWidth        = 640
	markerPreviewAudioBitrate = "64k"

	markerImageDuration = 5
	markerWebpFPS       = 12

	markerScreenshotQuality = 2
)

// markerPreviewDuration resolves how long a marker preview video should be.
// It honors an explicit, positive marker interval (endSeconds - seconds),
// capped by maxDuration when that is positive (maxDuration <= 0 disables the
// ceiling). Markers without a usable interval (nil end, or end <= start) fall
// back to defaultDuration. The boolean return is false when the resolved
// duration is non-positive — e.g. a misconfigured default — signalling that
// generation should be skipped rather than emitting a malformed ffmpeg call.
func markerPreviewDuration(seconds float64, endSeconds *float64, maxDuration int, defaultDuration int) (float64, bool) {
	duration := float64(defaultDuration)

	// The marker form permits end == start, so a non-positive interval is valid
	// user data, not an error: fall back to the default duration and warn.
	if endSeconds != nil {
		interval := *endSeconds - seconds
		switch {
		case interval <= 0:
			logger.Warnf("[generator] marker at %.2fs has non-positive interval (end=%.2f); using default duration", seconds, *endSeconds)
		case maxDuration <= 0 || interval <= float64(maxDuration):
			duration = interval
		default:
			duration = float64(maxDuration)
		}
	}

	return duration, duration > 0
}

// MarkerPreviewVideoOptions holds the settings for generating a marker preview video.
type MarkerPreviewVideoOptions struct {
	IncludeAudio    bool
	MaxDuration     int
	DefaultDuration int
	Codec           models.GeneratedVideoCodec
}

func (g Generator) MarkerPreviewVideo(ctx context.Context, input string, hash string, seconds float64, endSeconds *float64, options MarkerPreviewVideoOptions) error {
	lockCtx := g.LockManager.ReadLock(ctx, input)
	defer lockCtx.Cancel()

	output := g.MarkerPaths.GetVideoPreviewPath(hash, int(seconds))
	if !g.Overwrite {
		if exists, _ := fsutil.FileExists(output); exists {
			return nil
		}
	}

	duration, generate := markerPreviewDuration(seconds, endSeconds, options.MaxDuration, options.DefaultDuration)
	if !generate {
		logger.Warnf("[generator] marker at %.2fs resolved to a non-positive preview duration (%.2fs); skipping video preview generation — check the Default marker preview duration setting", seconds, duration)
		return nil
	}

	if err := g.generateFile(lockCtx, g.MarkerPaths, mp4Pattern, output, g.markerPreviewVideo(input, sceneMarkerOptions{
		Seconds:  seconds,
		Duration: duration,
		Audio:    options.IncludeAudio,
		Codec:    options.Codec,
	})); err != nil {
		return err
	}

	logger.Debug("created marker video: ", output)

	return nil
}

// markerPreviewPreset returns the fixed (not user-configurable) preset for marker previews.
// x265 veryslow is ~10x slower than x264 veryslow (33s vs 3s per 20s clip), and SVT-AV1's
// veryslow mapping (preset 4) is similarly slow, so only H.264 keeps veryslow.
func markerPreviewPreset(codec models.GeneratedVideoCodec) string {
	if codec == models.GeneratedVideoCodecHevc || codec == models.GeneratedVideoCodecAv1 {
		return "slow"
	}
	return "veryslow"
}

type sceneMarkerOptions struct {
	Seconds  float64
	Duration float64
	Audio    bool
	Codec    models.GeneratedVideoCodec
}

func (g Generator) markerPreviewVideo(input string, options sceneMarkerOptions) generateFn {
	return func(lockCtx *fsutil.LockContext, tmpFn string) error {
		codec := g.getPreviewVideoCodec(options.Codec)

		// keep the GPU initialised between marker jobs
		release := g.Encoder.HoldHWDevice(codec)
		defer release()

		// Try the full GPU pipeline first, falling back to CPU decoding if the GPU
		// cannot handle the source. See previewVideoChunkHW.
		if isNVENC(codec) {
			err := g.generate(lockCtx, g.markerPreviewVideoArgs(input, tmpFn, codec, options, true))
			if err == nil || lockCtx.Err() != nil {
				return err
			}
			logger.Warnf("[generator] full GPU marker preview failed for %s, falling back to CPU decoding: %v", input, err)
		}

		return g.generate(lockCtx, g.markerPreviewVideoArgs(input, tmpFn, codec, options, false))
	}
}

func (g Generator) markerPreviewVideoArgs(input string, output string, codec ffmpeg.VideoCodec, options sceneMarkerOptions, fullHW bool) ffmpeg.Args {
	useHardware := codec != VideoEncoder(options.Codec)
	fullHW = fullHW && isNVENC(codec)

	var videoFilter ffmpeg.VideoFilter
	videoFilter = videoFilter.ScaleWidth(markerPreviewWidth)

	var videoArgs ffmpeg.Args

	switch {
	case fullHW:
		// Full GPU: frames are decoded, scaled and encoded without leaving the GPU
		videoArgs = videoArgs.VideoFilter(fullHWScaleFilter(markerPreviewWidth))
		videoArgs = append(videoArgs,
			"-rc", "vbr",
			"-cq", "21",
			"-movflags", "+faststart",
		)
	case useHardware:
		// Hardware encoding only: decode and scale on CPU, then upload to the GPU
		if hwFilter := g.Encoder.HWFilterInit(codec, false); hwFilter != "" {
			videoFilter = ffmpeg.VideoFilter(string(videoFilter) + "," + string(hwFilter))
		}
		videoArgs = videoArgs.VideoFilter(videoFilter)
		videoArgs = append(videoArgs,
			"-rc", "vbr",
			"-cq", "21",
			"-movflags", "+faststart",
		)
	default:
		// Software encoding with the configured codec (H.264, HEVC or AV1)
		videoArgs = videoArgs.VideoFilter(videoFilter)
		_, codecArgs := videoEncoderArgs(options.Codec, markerPreviewPreset(options.Codec), 24)
		videoArgs = append(videoArgs, codecArgs...)
		videoArgs = append(videoArgs,
			"-movflags", "+faststart",
			"-threads", "4",
			"-sws_flags", "lanczos",
			"-strict", "-2",
		)
	}

	// Hardware device initialisation goes before the user's input args
	extraInputArgs := g.FFMpegConfig.GetTranscodeInputArgs()
	if useHardware {
		var hwArgs ffmpeg.Args
		hwArgs = g.Encoder.HWDeviceInit(hwArgs, codec, fullHW)
		extraInputArgs = append(hwArgs, extraInputArgs...)
	}

	trimOptions := transcoder.TranscodeOptions{
		Duration:        options.Duration,
		StartTime:       options.Seconds,
		OutputPath:      output,
		VideoCodec:      codec,
		VideoArgs:       videoArgs,
		ExtraInputArgs:  extraInputArgs,
		ExtraOutputArgs: g.FFMpegConfig.GetTranscodeOutputArgs(),
	}

	if options.Audio {
		var audioArgs ffmpeg.Args
		audioArgs = audioArgs.AudioBitrate(markerPreviewAudioBitrate)

		trimOptions.AudioCodec = ffmpeg.AudioCodecAAC
		trimOptions.AudioArgs = audioArgs
	}

	return transcoder.Transcode(input, trimOptions)
}

func (g Generator) SceneMarkerWebp(ctx context.Context, input string, hash string, seconds float64) error {
	lockCtx := g.LockManager.ReadLock(ctx, input)
	defer lockCtx.Cancel()

	output := g.MarkerPaths.GetWebpPreviewPath(hash, int(seconds))
	if !g.Overwrite {
		if exists, _ := fsutil.FileExists(output); exists {
			return nil
		}
	}

	if err := g.generateFile(lockCtx, g.MarkerPaths, webpPattern, output, g.sceneMarkerWebp(input, sceneMarkerOptions{
		Seconds: seconds,
	})); err != nil {
		return err
	}

	logger.Debug("created marker image: ", output)

	return nil
}

func (g Generator) sceneMarkerWebp(input string, options sceneMarkerOptions) generateFn {
	return func(lockCtx *fsutil.LockContext, tmpFn string) error {
		var videoFilter ffmpeg.VideoFilter
		videoFilter = videoFilter.ScaleWidth(markerPreviewWidth)
		videoFilter = videoFilter.Fps(markerWebpFPS)

		var videoArgs ffmpeg.Args
		videoArgs = videoArgs.VideoFilter(videoFilter)
		videoArgs = append(videoArgs,
			"-lossless", "1",
			"-q:v", "70",
			"-compression_level", "6",
			"-preset", "default",
			"-loop", "0",
			"-threads", "4",
		)

		trimOptions := transcoder.TranscodeOptions{
			Duration:   markerImageDuration,
			StartTime:  float64(options.Seconds),
			OutputPath: tmpFn,
			VideoCodec: ffmpeg.VideoCodecLibWebP,
			VideoArgs:  videoArgs,
		}

		args := transcoder.Transcode(input, trimOptions)

		return g.generate(lockCtx, args)
	}
}

func (g Generator) SceneMarkerScreenshot(ctx context.Context, input string, hash string, seconds float64, width int) error {
	lockCtx := g.LockManager.ReadLock(ctx, input)
	defer lockCtx.Cancel()

	output := g.MarkerPaths.GetScreenshotPath(hash, int(seconds))
	if !g.Overwrite {
		if exists, _ := fsutil.FileExists(output); exists {
			return nil
		}
	}

	if err := g.generateFile(lockCtx, g.MarkerPaths, jpgPattern, output, g.sceneMarkerScreenshot(input, SceneMarkerScreenshotOptions{
		Seconds: seconds,
		Width:   width,
	})); err != nil {
		return err
	}

	logger.Debug("created marker screenshot: ", output)

	return nil
}

type SceneMarkerScreenshotOptions struct {
	Seconds float64
	Width   int
}

func (g Generator) sceneMarkerScreenshot(input string, options SceneMarkerScreenshotOptions) generateFn {
	return func(lockCtx *fsutil.LockContext, tmpFn string) error {
		ssOptions := transcoder.ScreenshotOptions{
			OutputPath: tmpFn,
			OutputType: transcoder.ScreenshotOutputTypeImage2,
			Quality:    markerScreenshotQuality,
			Width:      options.Width,
		}

		args := transcoder.ScreenshotTime(input, options.Seconds, ssOptions)

		return g.generate(lockCtx, args)
	}
}
