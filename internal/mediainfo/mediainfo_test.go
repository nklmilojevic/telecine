package mediainfo_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
	"github.com/nklmilojevic/telecine/internal/organizer"
)

func requireFFmpegTools(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Fatalf("ffmpeg not available on PATH: %v", err)
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Fatalf("ffprobe not available on PATH: %v", err)
	}
}

func runFFmpeg(t *testing.T, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg %v failed: %v\n%s", args, err, string(out))
	}
}

func TestFFProbeIntegrationH264AAC(t *testing.T) {
	requireFFmpegTools(t)

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "sample.mkv")
	runFFmpeg(t,
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration=3:size=1280x720:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-ac", "2",
		"-metadata:s:a:0", "language=eng",
		"-f", "matroska",
		videoPath,
	)

	prober := mediainfo.NewFFProbe()
	mi, err := prober.Probe(context.Background(), videoPath)
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}

	if mi.VideoFormat != "h264" {
		t.Fatalf("VideoFormat = %q, want h264", mi.VideoFormat)
	}
	if mi.Width != 1280 || mi.Height != 720 || mi.Resolution != "1280x720" {
		t.Fatalf("dimensions = %dx%d (%q), want 1280x720", mi.Width, mi.Height, mi.Resolution)
	}
	if mi.VideoBitDepth != 8 {
		t.Fatalf("VideoBitDepth = %d, want 8", mi.VideoBitDepth)
	}
	if mi.VideoFPS != 24 {
		t.Fatalf("VideoFPS = %v, want 24", mi.VideoFPS)
	}
	if mi.ScanType != "Progressive" {
		t.Fatalf("ScanType = %q, want Progressive", mi.ScanType)
	}
	if mi.RuntimeSeconds != 3 {
		t.Fatalf("RuntimeSeconds = %d, want 3", mi.RuntimeSeconds)
	}
	if mi.AudioCodec != "aac" || mi.AudioChannels != 2 {
		t.Fatalf("audio = %q %dch, want aac 2ch", mi.AudioCodec, mi.AudioChannels)
	}
	if len(mi.AudioLanguages) != 1 || mi.AudioLanguages[0] != "eng" {
		t.Fatalf("AudioLanguages = %v, want [eng]", mi.AudioLanguages)
	}
	if mi.VideoHDRFormat != domain.HDRFormatNone {
		t.Fatalf("VideoHDRFormat = %q, want none", mi.VideoHDRFormat)
	}
}

func TestFFProbeIntegrationHEVC10BitCommentaryAndSubtitles(t *testing.T) {
	requireFFmpegTools(t)

	dir := t.TempDir()
	srtPath := filepath.Join(dir, "subs.srt")
	if err := os.WriteFile(srtPath, []byte("1\n00:00:00,000 --> 00:00:01,500\nHello world\n"), 0o600); err != nil {
		t.Fatalf("write srt: %v", err)
	}

	videoPath := filepath.Join(dir, "hevc_multi.mkv")
	runFFmpeg(t,
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration=2:size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=330:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=660:duration=2",
		"-i", srtPath,
		"-map", "0:v:0",
		"-map", "1:a:0",
		"-map", "2:a:0",
		"-map", "3:s:0",
		"-c:v", "libx265", "-pix_fmt", "yuv420p10le",
		"-c:a:0", "aac", "-ac:a:0", "2",
		"-disposition:a:0", "comment",
		"-metadata:s:a:0", "language=spa",
		"-metadata:s:a:0", "title=Director's Commentary",
		"-c:a:1", "ac3", "-ac:a:1", "6",
		"-disposition:a:1", "default",
		"-metadata:s:a:1", "language=eng",
		"-metadata:s:a:1", "title=Main English 5.1",
		"-c:s", "srt",
		"-metadata:s:s:0", "language=eng",
		"-f", "matroska",
		videoPath,
	)

	mi, err := mediainfo.NewFFProbe().Probe(context.Background(), videoPath)
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}

	if mi.VideoFormat != "hevc" {
		t.Fatalf("VideoFormat = %q, want hevc", mi.VideoFormat)
	}
	if mi.VideoBitDepth != 10 {
		t.Fatalf("VideoBitDepth = %d, want 10", mi.VideoBitDepth)
	}
	if mi.AudioCodec != "ac3" || mi.AudioChannels != 6 {
		t.Fatalf("primary audio = %q %dch, want ac3 6ch (commentary should be excluded)", mi.AudioCodec, mi.AudioChannels)
	}
	if len(mi.AudioLanguages) != 1 || mi.AudioLanguages[0] != "eng" {
		t.Fatalf("AudioLanguages = %v, want [eng]", mi.AudioLanguages)
	}
	if len(mi.AudioStreams) != 2 {
		t.Fatalf("len(AudioStreams) = %d, want 2", len(mi.AudioStreams))
	}
	if mi.AudioStreams[0].IsCommentary {
		t.Fatalf("expected AudioStreams[0] to be non-commentary primary stream")
	}
	if !mi.AudioStreams[1].IsCommentary {
		t.Fatalf("expected AudioStreams[1] to be flagged IsCommentary=true")
	}
	if len(mi.Subtitles) != 1 || mi.Subtitles[0] != "eng" {
		t.Fatalf("Subtitles = %v, want [eng]", mi.Subtitles)
	}
	if organizer.FormatAudioCodec(&mi.AudioStreams[0], "") != "AC3" {
		t.Fatalf("FormatAudioCodec = %q, want AC3", organizer.FormatAudioCodec(&mi.AudioStreams[0], ""))
	}
	if ch := organizer.FormatAudioChannels(&mi.AudioStreams[0]); ch != 5.1 {
		t.Fatalf("FormatAudioChannels = %v, want 5.1", ch)
	}
}

func TestFFProbeMaxOutputBytesRejection(t *testing.T) {
	requireFFmpegTools(t)

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "tiny.mkv")
	runFFmpeg(t,
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration=1:size=320x240:rate=24",
		"-c:v", "libx264", "-f", "matroska",
		videoPath,
	)

	prober := mediainfo.NewFFProbe(mediainfo.WithMaxOutputBytes(64))
	_, err := prober.Probe(context.Background(), videoPath)
	if !errors.Is(err, mediainfo.ErrOutputTooLarge) {
		t.Fatalf("expected ErrOutputTooLarge, got %v", err)
	}
}

func TestFFProbeTimeoutCancellation(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "slow-ffprobe")
	script := "#!/bin/sh\nexec sleep 2\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake script: %v", err)
	}
	dummyFile := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(dummyFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write dummy file: %v", err)
	}

	prober := mediainfo.NewFFProbe(
		mediainfo.WithBinary(fakeBin),
		mediainfo.WithTimeout(50*time.Millisecond),
	)
	start := time.Now()
	_, err := prober.Probe(context.Background(), dummyFile)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestDetectHDRFormat(t *testing.T) {
	side := func(types ...string) []map[string]any {
		out := make([]map[string]any, 0, len(types))
		for _, typ := range types {
			out = append(out, map[string]any{"side_data_type": typ})
		}
		return out
	}
	doviSide := func(compat int, extra ...string) []map[string]any {
		entry := map[string]any{
			"side_data_type": "DOVI configuration record",
		}
		if compat >= 0 {
			entry["dv_bl_signal_compatibility_id"] = compat
		}
		out := []map[string]any{entry}
		for _, typ := range extra {
			out = append(out, map[string]any{"side_data_type": typ})
		}
		return out
	}

	tests := []struct {
		name      string
		bitDepth  int
		primaries string
		transfer  string
		sideData  []map[string]any
		want      domain.HDRFormat
	}{
		{name: "8bit empty", bitDepth: 8, want: domain.HDRFormatNone},
		{name: "10bit bt709", bitDepth: 10, primaries: "bt709", transfer: "bt709", want: domain.HDRFormatNone},
		{name: "8bit bt2020 pq rejected", bitDepth: 8, primaries: "bt2020", transfer: "smpte2084", want: domain.HDRFormatNone},
		{name: "10bit bt2020 bt2020-10", bitDepth: 10, primaries: "bt2020", transfer: "bt2020-10", want: domain.HDRFormatNone},
		{name: "HLG10", bitDepth: 10, primaries: "bt2020", transfer: "arib-std-b67", want: domain.HDRFormatHLG10},
		{name: "PQ10", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", want: domain.HDRFormatPQ10},
		{name: "HDR10 mastering", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", sideData: side("Mastering display metadata"), want: domain.HDRFormatHDR10},
		{name: "HDR10 content light", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", sideData: side("Content light level metadata"), want: domain.HDRFormatHDR10},
		{name: "HDR10+", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", sideData: side("HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"), want: domain.HDRFormatHDR10Plus},
		{name: "DV no compat id", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", sideData: doviSide(-1), want: domain.HDRFormatDolbyVision},
		{name: "DV HDR10 compat 1", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", sideData: doviSide(1), want: domain.HDRFormatDolbyVisionHDR10},
		{name: "DV HDR10+ compat 1", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", sideData: doviSide(1, "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"), want: domain.HDRFormatDolbyVisionHDR10Pl},
		{name: "DV HDR10+ compat 6", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", sideData: doviSide(6, "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"), want: domain.HDRFormatDolbyVisionHDR10Pl},
		{name: "DV SDR compat 2", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", sideData: doviSide(2), want: domain.HDRFormatDolbyVisionSDR},
		{name: "DV HLG compat 4", bitDepth: 10, primaries: "bt2020", transfer: "smpte2084", sideData: doviSide(4), want: domain.HDRFormatDolbyVisionHLG},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mediainfo.DetectHDRFormat(tc.bitDepth, tc.primaries, tc.transfer, tc.sideData)
			if got != tc.want {
				t.Fatalf("DetectHDRFormat() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseFFProbeJSONComplexPayloads(t *testing.T) {
	t.Run("attached_pic skipped and TrueHD Atmos + DV HDR10+ detected", func(t *testing.T) {
		payload := `{
			"streams": [
				{
					"index": 0,
					"codec_name": "mjpeg",
					"codec_type": "video",
					"width": 600,
					"height": 900,
					"disposition": {"attached_pic": 1}
				},
				{
					"index": 1,
					"codec_name": "hevc",
					"codec_type": "video",
					"codec_tag_string": "hvc1",
					"profile": "Main 10",
					"width": 3840,
					"height": 2160,
					"pix_fmt": "yuv420p10le",
					"color_primaries": "bt2020",
					"color_transfer": "smpte2084",
					"field_order": "progressive",
					"r_frame_rate": "24000/1001",
					"bit_rate": "45000000",
					"side_data_list": [
						{"side_data_type": "DOVI configuration record", "dv_bl_signal_compatibility_id": 1},
						{"side_data_type": "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}
					]
				},
				{
					"index": 2,
					"codec_name": "ac3",
					"codec_type": "audio",
					"channels": 2,
					"channel_layout": "stereo",
					"disposition": {"comment": 1},
					"tags": {"language": "eng", "title": "Audio Description"}
				},
				{
					"index": 3,
					"codec_name": "truehd",
					"codec_type": "audio",
					"codec_tag_string": "thd+",
					"profile": "Dolby TrueHD + Dolby Atmos",
					"channels": 8,
					"channel_layout": "7.1",
					"bit_rate": "4200000",
					"tags": {"language": "eng", "title": "TrueHD Atmos 7.1"}
				},
				{
					"index": 4,
					"codec_name": "subrip",
					"codec_type": "subtitle",
					"disposition": {"forced": 1},
					"tags": {"language": "eng"}
				},
				{
					"index": 5,
					"codec_name": "subrip",
					"codec_type": "subtitle",
					"disposition": {"hearing_impaired": 1},
					"tags": {"language": "fra"}
				}
			],
			"format": {
				"format_name": "matroska,webm",
				"duration": "7200.500"
			}
		}`

		mi, err := mediainfo.ParseFFProbeJSON([]byte(payload))
		if err != nil {
			t.Fatalf("ParseFFProbeJSON failed: %v", err)
		}
		if mi.VideoFormat != "hevc" || mi.Width != 3840 || mi.Height != 2160 {
			t.Fatalf("unexpected video: %+v", mi)
		}
		if mi.VideoBitDepth != 10 {
			t.Fatalf("VideoBitDepth = %d, want 10", mi.VideoBitDepth)
		}
		if mi.VideoHDRFormat != domain.HDRFormatDolbyVisionHDR10Pl {
			t.Fatalf("VideoHDRFormat = %q, want dolby_vision_hdr10_plus", mi.VideoHDRFormat)
		}
		if mi.AudioCodec != "truehd" || !mi.AudioAtmos || mi.AudioChannels != 8 {
			t.Fatalf("unexpected primary audio: codec=%q atmos=%v ch=%d", mi.AudioCodec, mi.AudioAtmos, mi.AudioChannels)
		}
		if organizer.FormatAudioCodec(&mi.AudioStreams[0], "") != "TrueHD Atmos" {
			t.Fatalf("FormatAudioCodec = %q, want TrueHD Atmos", organizer.FormatAudioCodec(&mi.AudioStreams[0], ""))
		}
		if organizer.FormatVideoDynamicRangeType(mi) != "DV HDR10Plus" {
			t.Fatalf("FormatVideoDynamicRangeType = %q, want DV HDR10Plus", organizer.FormatVideoDynamicRangeType(mi))
		}
		if len(mi.Subtitles) != 2 || mi.Subtitles[0] != "eng" || mi.Subtitles[1] != "fra" {
			t.Fatalf("Subtitles = %v, want [eng fra]", mi.Subtitles)
		}
		if !mi.SubtitleStreams[0].Forced || !mi.SubtitleStreams[1].HearingImpaired {
			t.Fatalf("subtitle flags mismatch: %+v", mi.SubtitleStreams)
		}
	})

	t.Run("E-AC-3 Atmos and DTS:X detection", func(t *testing.T) {
		eac3Payload := `{
			"streams": [
				{"index": 0, "codec_name": "av1", "codec_type": "video", "width": 1920, "height": 1080, "pix_fmt": "yuv420p10le"},
				{"index": 1, "codec_name": "eac3", "codec_type": "audio", "codec_tag_string": "ec+3", "profile": "Dolby Digital Plus + Dolby Atmos", "channels": 6, "channel_layout": "5.1(side)", "tags": {"language": "eng"}}
			],
			"format": {"format_name": "mp4", "duration": "120.0"}
		}`
		mi, err := mediainfo.ParseFFProbeJSON([]byte(eac3Payload))
		if err != nil {
			t.Fatalf("eac3 parse failed: %v", err)
		}
		if mi.VideoFormat != "av1" || mi.AudioCodec != "eac3" || !mi.AudioAtmos {
			t.Fatalf("unexpected eac3 atmos result: %+v", mi)
		}
		if organizer.FormatAudioCodec(&mi.AudioStreams[0], "") != "EAC3 Atmos" {
			t.Fatalf("FormatAudioCodec = %q, want EAC3 Atmos", organizer.FormatAudioCodec(&mi.AudioStreams[0], ""))
		}

		dtsxPayload := `{
			"streams": [
				{"index": 0, "codec_name": "vc1", "codec_type": "video", "width": 1920, "height": 1080, "field_order": "tb"},
				{"index": 1, "codec_name": "dts", "codec_type": "audio", "profile": "DTS-HD MA + DTS:X", "channels": 8, "channel_layout": "7.1", "tags": {"language": "jpn"}}
			],
			"format": {"format_name": "matroska", "duration": "600.0"}
		}`
		mi2, err := mediainfo.ParseFFProbeJSON([]byte(dtsxPayload))
		if err != nil {
			t.Fatalf("dtsx parse failed: %v", err)
		}
		if mi2.ScanType != "Interlaced" {
			t.Fatalf("ScanType = %q, want Interlaced", mi2.ScanType)
		}
		if mi2.AudioCodec != "dts" || mi2.AudioLanguages[0] != "jpn" {
			t.Fatalf("unexpected dtsx result: %+v", mi2)
		}
		if organizer.FormatAudioCodec(&mi2.AudioStreams[0], "") != "DTS-X" {
			t.Fatalf("FormatAudioCodec = %q, want DTS-X", organizer.FormatAudioCodec(&mi2.AudioStreams[0], ""))
		}
	})

	t.Run("DTS-HD MA, PCM, XviD, MBAFF, and only-commentary fallback", func(t *testing.T) {
		payload := `{
			"streams": [
				{"index": 0, "codec_name": "mpeg4", "codec_type": "video", "codec_tag_string": "XVID", "width": 720, "height": 480, "field_order": "mbaff"},
				{"index": 1, "codec_name": "pcm_s24le", "codec_type": "audio", "channels": 2, "tags": {"language": "eng", "title": "Director's Commentary"}}
			],
			"format": {"format_name": "avi", "duration": "90.0"}
		}`
		mi, err := mediainfo.ParseFFProbeJSON([]byte(payload))
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if mi.VideoFormat != "mpeg4" || mi.VideoCodecID != "XVID" || mi.ScanType != "MBAFF" {
			t.Fatalf("unexpected video: %+v", mi)
		}
		if organizer.FormatVideoCodec(mi, "") != "XviD" {
			t.Fatalf("FormatVideoCodec = %q, want XviD", organizer.FormatVideoCodec(mi, ""))
		}
		if mi.AudioCodec != "pcm" || !mi.AudioStreams[0].IsCommentary {
			t.Fatalf("expected commentary fallback pcm, got %+v", mi)
		}
	})

	t.Run("attached_pic only produces empty video fields", func(t *testing.T) {
		payload := `{
			"streams": [
				{"index": 0, "codec_name": "mjpeg", "codec_type": "video", "width": 500, "height": 500, "disposition": {"attached_pic": 1}},
				{"index": 1, "codec_name": "flac", "codec_type": "audio", "channels": 2, "tags": {"language": "eng"}}
			],
			"format": {"format_name": "flac", "duration": "180.0"}
		}`
		mi, err := mediainfo.ParseFFProbeJSON([]byte(payload))
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		if mi.VideoFormat != "" {
			t.Fatalf("VideoFormat = %q, want empty when only attached_pic exists", mi.VideoFormat)
		}
		if mi.AudioCodec != "flac" {
			t.Fatalf("AudioCodec = %q, want flac", mi.AudioCodec)
		}
	})
}

func TestFFProbeFrameSideDataHDR10Plus(t *testing.T) {
	t.Run("probes first video frame side_data_type for HDR10+", func(t *testing.T) {
		dir := t.TempDir()
		dummyFile := filepath.Join(dir, "hdr10plus.mkv")
		if err := os.WriteFile(dummyFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("write dummy file: %v", err)
		}

		fakeBin := filepath.Join(dir, "fake-ffprobe")
		script := `#!/bin/sh
case " $* " in
  *" -show_entries frame_side_data=side_data_type "*)
    case " $* " in
      *" -select_streams 0 "*) ;;
      *) echo "unexpected stream selector: $*" >&2; exit 2 ;;
    esac
    case " $* " in
      *" -read_intervals %+#1 "*) ;;
      *) echo "missing read_intervals: $*" >&2; exit 3 ;;
    esac
    cat <<'JSON'
{
  "frames": [
    {
      "side_data_list": [
        {"side_data_type": "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}
      ]
    }
  ]
}
JSON
    ;;
  *)
    cat <<'JSON'
{
  "streams": [
    {
      "index": 0,
      "codec_name": "hevc",
      "codec_type": "video",
      "width": 3840,
      "height": 2160,
      "pix_fmt": "yuv420p10le",
      "color_primaries": "bt2020",
      "color_transfer": "smpte2084",
      "side_data_list": [
        {"side_data_type": "Mastering display metadata"}
      ]
    }
  ],
  "format": {"format_name": "matroska", "duration": "120.0"}
}
JSON
    ;;
esac
`
		if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake ffprobe: %v", err)
		}

		mi, err := mediainfo.NewFFProbe(mediainfo.WithBinary(fakeBin)).Probe(context.Background(), dummyFile)
		if err != nil {
			t.Fatalf("Probe failed: %v", err)
		}
		if mi.VideoHDRFormat != domain.HDRFormatHDR10Plus {
			t.Fatalf("VideoHDRFormat = %q, want %q", mi.VideoHDRFormat, domain.HDRFormatHDR10Plus)
		}
	})

	t.Run("probes primary video absolute stream index after audio and attached_pic for DV HDR10+", func(t *testing.T) {
		dir := t.TempDir()
		dummyFile := filepath.Join(dir, "dv_hdr10plus.mkv")
		if err := os.WriteFile(dummyFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("write dummy file: %v", err)
		}

		fakeBin := filepath.Join(dir, "fake-ffprobe-dv")
		script := `#!/bin/sh
case " $* " in
  *" -show_entries frame_side_data=side_data_type "*)
    case " $* " in
      *" -select_streams 2 "*) ;;
      *) echo "expected -select_streams 2, got: $*" >&2; exit 2 ;;
    esac
    cat <<'JSON'
{
  "frames": [
    {
      "side_data_list": [
        {"side_data_type": "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}
      ]
    }
  ]
}
JSON
    ;;
  *)
    cat <<'JSON'
{
  "streams": [
    {
      "index": 0,
      "codec_name": "aac",
      "codec_type": "audio",
      "channels": 2
    },
    {
      "index": 1,
      "codec_name": "mjpeg",
      "codec_type": "video",
      "width": 600,
      "height": 900,
      "disposition": {"attached_pic": 1}
    },
    {
      "index": 2,
      "codec_name": "hevc",
      "codec_type": "video",
      "width": 3840,
      "height": 2160,
      "pix_fmt": "yuv420p10le",
      "color_primaries": "bt2020",
      "color_transfer": "smpte2084",
      "side_data_list": [
        {"side_data_type": "DOVI configuration record", "dv_bl_signal_compatibility_id": 1}
      ]
    }
  ],
  "format": {"format_name": "matroska", "duration": "120.0"}
}
JSON
    ;;
esac
`
		if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake ffprobe: %v", err)
		}

		mi, err := mediainfo.NewFFProbe(mediainfo.WithBinary(fakeBin)).Probe(context.Background(), dummyFile)
		if err != nil {
			t.Fatalf("Probe failed: %v", err)
		}
		if mi.VideoHDRFormat != domain.HDRFormatDolbyVisionHDR10Pl {
			t.Fatalf("VideoHDRFormat = %q, want %q", mi.VideoHDRFormat, domain.HDRFormatDolbyVisionHDR10Pl)
		}
	})

	t.Run("propagates cancellation, deadline, and output-limit errors from frame pass", func(t *testing.T) {
		dir := t.TempDir()
		dummyFile := filepath.Join(dir, "cancel.mkv")
		if err := os.WriteFile(dummyFile, []byte("x"), 0o600); err != nil {
			t.Fatalf("write dummy file: %v", err)
		}

		streamJSON := `{
  "streams": [
    {
      "index": 0,
      "codec_name": "hevc",
      "codec_type": "video",
      "width": 3840,
      "height": 2160,
      "pix_fmt": "yuv420p10le",
      "color_primaries": "bt2020",
      "color_transfer": "smpte2084"
    }
  ],
  "format": {"format_name": "matroska", "duration": "120.0"}
}`

		t.Run("context cancelled during frame pass", func(t *testing.T) {
			marker := filepath.Join(dir, "pass2-started")
			fakeBin := filepath.Join(dir, "fake-ffprobe-cancel")
			script := "#!/bin/sh\n" +
				"case \" $* \" in\n" +
				"  *\" -show_entries frame_side_data=side_data_type \"*)\n" +
				"    touch \"" + marker + "\"\n" +
				"    exec sleep 10\n" +
				"    ;;\n" +
				"  *)\n" +
				"    cat <<'JSON'\n" + streamJSON + "\nJSON\n" +
				"    ;;\n" +
				"esac\n"
			if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
				t.Fatalf("write fake ffprobe: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(marker); err == nil {
						cancel()
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()

			_, err := mediainfo.NewFFProbe(mediainfo.WithBinary(fakeBin), mediainfo.WithTimeout(5*time.Second)).Probe(ctx, dummyFile)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled from second pass, got %v", err)
			}
		})

		t.Run("deadline exceeded during frame pass", func(t *testing.T) {
			fakeBin := filepath.Join(dir, "fake-ffprobe-timeout")
			script := "#!/bin/sh\n" +
				"case \" $* \" in\n" +
				"  *\" -show_entries frame_side_data=side_data_type \"*)\n" +
				"    exec sleep 10\n" +
				"    ;;\n" +
				"  *)\n" +
				"    cat <<'JSON'\n" + streamJSON + "\nJSON\n" +
				"    ;;\n" +
				"esac\n"
			if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
				t.Fatalf("write fake ffprobe: %v", err)
			}

			_, err := mediainfo.NewFFProbe(mediainfo.WithBinary(fakeBin), mediainfo.WithTimeout(250*time.Millisecond)).Probe(context.Background(), dummyFile)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected context.DeadlineExceeded from second pass, got %v", err)
			}
		})

		t.Run("ErrOutputTooLarge during frame pass", func(t *testing.T) {
			fakeBin := filepath.Join(dir, "fake-ffprobe-toolarge")
			script := "#!/bin/sh\n" +
				"case \" $* \" in\n" +
				"  *\" -show_entries frame_side_data=side_data_type \"*)\n" +
				"    awk 'BEGIN { for (i = 0; i < 4096; i++) printf \"x\" }'\n" +
				"    ;;\n" +
				"  *)\n" +
				"    cat <<'JSON'\n" + streamJSON + "\nJSON\n" +
				"    ;;\n" +
				"esac\n"
			if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
				t.Fatalf("write fake ffprobe: %v", err)
			}

			_, err := mediainfo.NewFFProbe(mediainfo.WithBinary(fakeBin), mediainfo.WithMaxOutputBytes(1024)).Probe(context.Background(), dummyFile)
			if !errors.Is(err, mediainfo.ErrOutputTooLarge) {
				t.Fatalf("expected ErrOutputTooLarge from second pass, got %v", err)
			}
		})
	})

	t.Run("real ffprobe decodes frame side_data_type to classify HDR10", func(t *testing.T) {
		requireFFmpegTools(t)

		dir := t.TempDir()
		videoPath := filepath.Join(dir, "hdr10_frame_side_data.mkv")
		runFFmpeg(t,
			"-y",
			"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo:d=0.2",
			"-f", "lavfi", "-i", "testsrc=duration=0.2:size=64x64:rate=24",
			"-map", "0:a", "-map", "1:v",
			"-c:a", "aac",
			"-c:v", "libx265", "-pix_fmt", "yuv420p10le",
			"-x265-params", "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400",
			"-f", "matroska",
			videoPath,
		)

		// Prove the first pass alone lacks Mastering/Content-Light side data and only sees PQ10.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		streamOnlyOut, err := exec.CommandContext(ctx, "ffprobe",
			"-v", "quiet",
			"-print_format", "json",
			"-show_format",
			"-show_streams",
			"--",
			videoPath,
		).Output()
		if err != nil {
			t.Fatalf("stream-only ffprobe failed: %v", err)
		}
		streamOnlyMI, err := mediainfo.ParseFFProbeJSON(streamOnlyOut)
		if err != nil {
			t.Fatalf("ParseFFProbeJSON failed: %v", err)
		}
		if streamOnlyMI.VideoHDRFormat != domain.HDRFormatPQ10 {
			t.Fatalf("stream-only VideoHDRFormat = %q, want %q (fixture must rely on frame pass)", streamOnlyMI.VideoHDRFormat, domain.HDRFormatPQ10)
		}

		// Probe must run the second frame pass against absolute stream index 1 and decode Mastering/Content-Light side_data_type.
		mi, err := mediainfo.NewFFProbe().Probe(context.Background(), videoPath)
		if err != nil {
			t.Fatalf("Probe failed on HDR10 frame-side-data stream: %v", err)
		}
		if mi.VideoHDRFormat != domain.HDRFormatHDR10 {
			t.Fatalf("VideoHDRFormat = %q, want %q (second pass must decode frame side_data_type)", mi.VideoHDRFormat, domain.HDRFormatHDR10)
		}
	})
}
