package mediainfo

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	sideDataDOVIConfig     = "DOVI configuration record"
	sideDataHDR10Plus      = "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"
	sideDataMastering      = "Mastering display metadata"
	sideDataContentLight   = "Content light level metadata"
	commentaryDisposition  = "comment"
	descriptiveDisposition = "descriptions"
	visualImpairedDisp     = "visual_impaired"
)

type ffprobeOutput struct {
	Streams []ffprobeStream `json:"streams"`
	Format  ffprobeFormat   `json:"format"`
	Frames  []ffprobeFrame  `json:"frames"`
}

type ffprobeFormat struct {
	FormatName string            `json:"format_name"`
	Duration   string            `json:"duration"`
	BitRate    string            `json:"bit_rate"`
	Tags       map[string]string `json:"tags"`
}

type ffprobeFrame struct {
	SideDataList []map[string]any `json:"side_data_list"`
}

type ffprobeStream struct {
	Index            int               `json:"index"`
	CodecName        string            `json:"codec_name"`
	CodecType        string            `json:"codec_type"`
	CodecTagString   string            `json:"codec_tag_string"`
	Profile          string            `json:"profile"`
	Width            int               `json:"width"`
	Height           int               `json:"height"`
	PixFmt           string            `json:"pix_fmt"`
	ColorPrimaries   string            `json:"color_primaries"`
	ColorTransfer    string            `json:"color_transfer"`
	FieldOrder       string            `json:"field_order"`
	RFrameRate       string            `json:"r_frame_rate"`
	AvgFrameRate     string            `json:"avg_frame_rate"`
	BitsPerRawSample string            `json:"bits_per_raw_sample"`
	BitRate          string            `json:"bit_rate"`
	Duration         string            `json:"duration"`
	Channels         int               `json:"channels"`
	ChannelLayout    string            `json:"channel_layout"`
	Disposition      map[string]int    `json:"disposition"`
	Tags             map[string]string `json:"tags"`
	SideDataList     []map[string]any  `json:"side_data_list"`
}

// ParseFFProbeJSON parses raw ffprobe JSON output into a domain.MediaInfo model.
func ParseFFProbeJSON(data []byte) (*domain.MediaInfo, error) {
	raw, err := decodeFFProbeJSON(data)
	if err != nil {
		return nil, err
	}
	return parseFFProbeOutput(raw), nil
}

func decodeFFProbeJSON(data []byte) (ffprobeOutput, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return ffprobeOutput{}, errors.New("empty ffprobe JSON")
	}

	var raw ffprobeOutput
	if err := json.Unmarshal(data, &raw); err != nil {
		return ffprobeOutput{}, fmt.Errorf("unmarshal ffprobe JSON: %w", err)
	}
	return raw, nil
}

func parseFFProbeOutput(raw ffprobeOutput) *domain.MediaInfo {
	streams := append([]ffprobeStream(nil), raw.Streams...)
	sort.SliceStable(streams, func(i, j int) bool {
		return streams[i].Index < streams[j].Index
	})

	var videoCandidates []ffprobeStream
	var audioCandidates []ffprobeStream
	var subCandidates []ffprobeStream

	for _, s := range streams {
		switch strings.ToLower(strings.TrimSpace(s.CodecType)) {
		case "video":
			if s.Disposition["attached_pic"] == 1 || s.Disposition["timed_thumbnails"] == 1 {
				continue
			}
			videoCandidates = append(videoCandidates, s)
		case "audio":
			audioCandidates = append(audioCandidates, s)
		case "subtitle":
			subCandidates = append(subCandidates, s)
		}
	}

	mi := &domain.MediaInfo{
		SchemaRevision:  CurrentSchemaRevision,
		ContainerFormat: strings.TrimSpace(raw.Format.FormatName),
		VideoHDRFormat:  domain.HDRFormatNone,
	}

	primaryVideo, hasVideo := selectPrimaryVideoStream(videoCandidates)
	var frameSideData []map[string]any
	if len(raw.Frames) > 0 {
		frameSideData = raw.Frames[0].SideDataList
	}

	if hasVideo {
		populateVideoInfo(mi, primaryVideo, raw.Format, frameSideData)
	}

	primaryAudio, hasAudio := populateAudioInfo(mi, audioCandidates)
	populateSubtitleInfo(mi, subCandidates)

	var videoDur, audioDur, formatDur float64
	if hasVideo {
		videoDur = streamDurationSeconds(primaryVideo)
	}
	if hasAudio {
		audioDur = streamDurationSeconds(primaryAudio)
	}
	formatDur = parseFloatString(raw.Format.Duration)

	mi.RuntimeSeconds = bestRuntimeSeconds(videoDur, audioDur, formatDur)

	return mi
}

// primaryVideoFrameProbeSelector reports whether the primary video stream may carry
// frame-level HDR side data (such as HDR10+ dynamic metadata) and returns the ffprobe
// stream specifier (e.g. "v:0") for that stream.
func primaryVideoFrameProbeSelector(raw ffprobeOutput) (string, bool) {
	if len(raw.Frames) > 0 {
		return "", false
	}

	streams := append([]ffprobeStream(nil), raw.Streams...)
	sort.SliceStable(streams, func(i, j int) bool {
		return streams[i].Index < streams[j].Index
	})

	var (
		videoCandidates []ffprobeStream
		videoOrdinals   []int
		ordinal         int
	)
	for _, s := range streams {
		if !strings.EqualFold(strings.TrimSpace(s.CodecType), "video") {
			continue
		}
		curOrdinal := ordinal
		ordinal++
		if s.Disposition["attached_pic"] == 1 || s.Disposition["timed_thumbnails"] == 1 {
			continue
		}
		videoCandidates = append(videoCandidates, s)
		videoOrdinals = append(videoOrdinals, curOrdinal)
	}

	if len(videoCandidates) == 0 {
		return "", false
	}
	selectedIdx := 0
	for i, s := range videoCandidates {
		if !isImageCodec(s.CodecName) {
			selectedIdx = i
			break
		}
	}
	primaryVideo := videoCandidates[selectedIdx]

	if detectBitDepth(primaryVideo.BitsPerRawSample, primaryVideo.PixFmt) < 10 {
		return "", false
	}
	if _, hasHDR10Plus := findSideData(primaryVideo.SideDataList, sideDataHDR10Plus); hasHDR10Plus {
		return "", false
	}

	_, hasDOVI := findSideData(primaryVideo.SideDataList, sideDataDOVIConfig)
	isBT2020PQ := strings.EqualFold(strings.TrimSpace(primaryVideo.ColorPrimaries), "bt2020") &&
		strings.EqualFold(strings.TrimSpace(primaryVideo.ColorTransfer), "smpte2084")
	if !hasDOVI && !isBT2020PQ {
		return "", false
	}

	return fmt.Sprintf("v:%d", videoOrdinals[selectedIdx]), true
}

func selectPrimaryVideoStream(candidates []ffprobeStream) (ffprobeStream, bool) {
	if len(candidates) == 0 {
		return ffprobeStream{}, false
	}
	for _, s := range candidates {
		if !isImageCodec(s.CodecName) {
			return s, true
		}
	}
	return candidates[0], true
}

func isImageCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "mjpeg", "png", "webp", "bmp", "gif", "tiff", "jpeg2000":
		return true
	default:
		return false
	}
}

func populateVideoInfo(mi *domain.MediaInfo, v ffprobeStream, format ffprobeFormat, frameSideData []map[string]any) {
	videoFormat, codecID := normalizeVideoCodec(v.CodecName, v.CodecTagString)
	mi.VideoFormat = videoFormat
	mi.VideoCodecID = codecID
	mi.VideoProfile = strings.TrimSpace(v.Profile)
	mi.Width = v.Width
	mi.Height = v.Height
	if v.Width > 0 && v.Height > 0 {
		mi.Resolution = fmt.Sprintf("%dx%d", v.Width, v.Height)
	}

	mi.VideoBitDepth = detectBitDepth(v.BitsPerRawSample, v.PixFmt)
	mi.VideoFPS = parseFrameRate(v.RFrameRate, v.AvgFrameRate)
	mi.VideoBitrate = extractStreamBitrate(v, format)
	mi.ScanType = detectScanType(v)
	mi.VideoColourPrimaries = strings.TrimSpace(v.ColorPrimaries)
	mi.VideoTransferCharacteristics = strings.TrimSpace(v.ColorTransfer)

	mi.VideoMultiViewCount = 1
	if stereo := strings.TrimSpace(tagValue(v.Tags, "stereo_mode")); stereo != "" && !strings.EqualFold(stereo, "mono") {
		mi.VideoMultiViewCount = 2
	}

	combinedSideData := make([]map[string]any, 0, len(v.SideDataList)+len(frameSideData))
	combinedSideData = append(combinedSideData, v.SideDataList...)
	combinedSideData = append(combinedSideData, frameSideData...)
	mi.VideoHDRFormat = DetectHDRFormat(mi.VideoBitDepth, mi.VideoColourPrimaries, mi.VideoTransferCharacteristics, combinedSideData)
}

var videoCodecAliases = map[string]string{
	"h264":       "h264",
	"avc":        "h264",
	"avc1":       "h264",
	"x264":       "h264",
	"hevc":       "hevc",
	"h265":       "hevc",
	"hev1":       "hevc",
	"hvc1":       "hevc",
	"x265":       "hevc",
	"av1":        "av1",
	"av01":       "av1",
	"mpeg2video": "mpeg2video",
	"mpeg2":      "mpeg2video",
	"mpeg1video": "mpeg1video",
	"mpeg1":      "mpeg1video",
	"vc1":        "vc1",
	"vc-1":       "vc1",
	"wvc1":       "vc1",
	"vp9":        "vp9",
	"vp09":       "vp9",
	"vp8":        "vp8",
	"vp08":       "vp8",
	"mpeg4":      "mpeg4",
	"xvid":       "mpeg4",
	"divx":       "mpeg4",
}

func normalizeVideoCodec(codecName, codecTag string) (string, string) {
	rawCodec := strings.ToLower(strings.TrimSpace(codecName))
	tag := strings.TrimSpace(codecTag)
	if canonical, ok := videoCodecAliases[rawCodec]; ok {
		if rawCodec == "xvid" && (tag == "" || tag == "[0][0][0][0]") {
			tag = "XVID"
		}
		if rawCodec == "divx" && (tag == "" || tag == "[0][0][0][0]") {
			tag = "DIVX"
		}
		return canonical, tag
	}
	return rawCodec, tag
}

func detectBitDepth(bitsPerRawSample, pixFmt string) int {
	if bits, err := strconv.Atoi(strings.TrimSpace(bitsPerRawSample)); err == nil && bits > 0 {
		return bits
	}
	pf := strings.ToLower(strings.TrimSpace(pixFmt))
	if pf == "" {
		return 8
	}
	for _, marker := range []string{"16le", "16be", "p016", "p216", "p416"} {
		if strings.Contains(pf, marker) {
			return 16
		}
	}
	for _, marker := range []string{"12le", "12be", "p012", "p212", "p412"} {
		if strings.Contains(pf, marker) {
			return 12
		}
	}
	for _, marker := range []string{"10le", "10be", "p010", "p210", "p410"} {
		if strings.Contains(pf, marker) {
			return 10
		}
	}
	return 8
}

func detectScanType(v ffprobeStream) string {
	fieldOrder := strings.ToLower(strings.TrimSpace(v.FieldOrder))
	scanTag := strings.ToLower(strings.TrimSpace(tagValue(v.Tags, "scan_type")))
	if scanTag == "mbaff" || fieldOrder == "mbaff" {
		return "MBAFF"
	}
	switch fieldOrder {
	case "tt", "bb", "tb", "bt":
		return "Interlaced"
	}
	if scanTag == "interlaced" {
		return "Interlaced"
	}
	return "Progressive"
}

// DetectHDRFormat classifies the video stream's HDR/Dolby Vision format using Radarr's rules.
func DetectHDRFormat(bitDepth int, colorPrimaries, transferFunction string, sideData []map[string]any) domain.HDRFormat {
	if bitDepth < 10 {
		return domain.HDRFormatNone
	}

	if dovi, ok := findSideData(sideData, sideDataDOVIConfig); ok {
		_, hasHDR10Plus := findSideData(sideData, sideDataHDR10Plus)
		compatID, hasCompatID := intFromAny(dovi["dv_bl_signal_compatibility_id"])
		if hasCompatID {
			switch compatID {
			case 1, 6:
				if hasHDR10Plus {
					return domain.HDRFormatDolbyVisionHDR10Pl
				}
				return domain.HDRFormatDolbyVisionHDR10
			case 2:
				return domain.HDRFormatDolbyVisionSDR
			case 4:
				return domain.HDRFormatDolbyVisionHLG
			}
		}
		return domain.HDRFormatDolbyVision
	}

	primaries := strings.ToLower(strings.TrimSpace(colorPrimaries))
	transfer := strings.ToLower(strings.TrimSpace(transferFunction))
	if primaries != "bt2020" {
		return domain.HDRFormatNone
	}

	switch transfer {
	case "arib-std-b67":
		return domain.HDRFormatHLG10
	case "smpte2084":
		if _, ok := findSideData(sideData, sideDataHDR10Plus); ok {
			return domain.HDRFormatHDR10Plus
		}
		if _, ok := findSideData(sideData, sideDataMastering); ok {
			return domain.HDRFormatHDR10
		}
		if _, ok := findSideData(sideData, sideDataContentLight); ok {
			return domain.HDRFormatHDR10
		}
		return domain.HDRFormatPQ10
	default:
		return domain.HDRFormatNone
	}
}

func findSideData(sideData []map[string]any, target string) (map[string]any, bool) {
	for _, entry := range sideData {
		rawType, ok := entry["side_data_type"].(string)
		if ok && strings.EqualFold(strings.TrimSpace(rawType), target) {
			return entry, true
		}
	}
	return nil, false
}

func intFromAny(v any) (int, bool) {
	switch val := v.(type) {
	case int:
		return val, true
	case int64:
		return int(val), true
	case float64:
		return int(val), true
	case json.Number:
		n, err := val.Int64()
		return int(n), err == nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(val))
		return n, err == nil
	default:
		return 0, false
	}
}

func populateAudioInfo(mi *domain.MediaInfo, streams []ffprobeStream) (ffprobeStream, bool) {
	if len(streams) == 0 {
		return ffprobeStream{}, false
	}

	type classifiedAudio struct {
		raw   ffprobeStream
		model domain.AudioStream
	}

	var nonCommentary []classifiedAudio
	var commentary []classifiedAudio

	for _, s := range streams {
		title := strings.TrimSpace(tagValue(s.Tags, "title", "name"))
		lang := strings.TrimSpace(tagValue(s.Tags, "language"))
		if lang == "" {
			lang = "und"
		}
		codecName := strings.ToLower(strings.TrimSpace(s.CodecName))
		profile := strings.TrimSpace(s.Profile)
		codecID := strings.TrimSpace(s.CodecTagString)
		isComm := isCommentaryAudio(s, title)
		isAtmos := isAtmosAudio(codecName, codecID, profile, title, s.SideDataList)
		if isDTSXAudio(codecName, profile, title, s.SideDataList) && !strings.Contains(strings.ToLower(profile), "dts:x") {
			profile = "DTS:X"
		}

		channelPos := strings.TrimSpace(s.ChannelLayout)
		if channelPos == "" && s.Channels > 0 {
			channelPos = defaultChannelLayout(s.Channels)
		}

		model := domain.AudioStream{
			Language:         strings.ToLower(lang),
			Format:           codecName,
			CodecID:          codecID,
			Profile:          profile,
			Bitrate:          extractStreamBitrate(s, ffprobeFormat{}),
			Channels:         s.Channels,
			ChannelPositions: channelPos,
			Title:            title,
			IsAtmos:          isAtmos,
			IsCommentary:     isComm,
		}

		item := classifiedAudio{raw: s, model: model}
		if isComm {
			commentary = append(commentary, item)
		} else {
			nonCommentary = append(nonCommentary, item)
		}
	}

	// Keep non-commentary streams before commentary so AudioStreams[0] is the primary track.
	ordered := make([]classifiedAudio, 0, len(streams))
	if len(nonCommentary) > 0 {
		ordered = append(ordered, nonCommentary...)
		ordered = append(ordered, commentary...)
	} else {
		ordered = append(ordered, commentary...)
	}

	mi.AudioStreams = make([]domain.AudioStream, len(ordered))
	for i, item := range ordered {
		mi.AudioStreams[i] = item.model
	}

	primary := ordered[0]
	mi.AudioCodec = normalizePrimaryAudioCodec(primary.model)
	mi.AudioChannels = primary.model.Channels
	mi.AudioAtmos = primary.model.IsAtmos

	langSource := nonCommentary
	if len(langSource) == 0 {
		langSource = commentary
	}
	mi.AudioLanguages = collectDistinctLanguages(langSource, func(a classifiedAudio) string {
		return a.model.Language
	})

	return primary.raw, true
}

func isCommentaryAudio(s ffprobeStream, title string) bool {
	if s.Disposition[commentaryDisposition] == 1 ||
		s.Disposition[descriptiveDisposition] == 1 ||
		s.Disposition[visualImpairedDisp] == 1 {
		return true
	}
	lower := strings.ToLower(title)
	for _, kw := range []string{
		"commentary",
		"director's commentary",
		"directors commentary",
		"audio description",
		"descriptive audio",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func isAtmosAudio(codecName, codecID, profile, title string, sideData []map[string]any) bool {
	if codecID == "thd+" || codecID == "ec+3" {
		return true
	}
	if strings.Contains(strings.ToLower(profile), "atmos") {
		return true
	}
	if strings.Contains(strings.ToLower(title), "atmos") {
		return true
	}
	for _, entry := range sideData {
		if rawType, ok := entry["side_data_type"].(string); ok && strings.Contains(strings.ToLower(rawType), "atmos") {
			return true
		}
	}
	_ = codecName
	return false
}

func isDTSXAudio(codecName, profile, title string, sideData []map[string]any) bool {
	if codecName != "dts" {
		return false
	}
	for _, s := range []string{profile, title} {
		lower := strings.ToLower(s)
		if strings.Contains(lower, "dts:x") || strings.Contains(lower, "dts-x") {
			return true
		}
	}
	for _, entry := range sideData {
		if rawType, ok := entry["side_data_type"].(string); ok {
			lower := strings.ToLower(rawType)
			if strings.Contains(lower, "dts:x") || strings.Contains(lower, "dts-x") {
				return true
			}
		}
	}
	return false
}

func normalizePrimaryAudioCodec(a domain.AudioStream) string {
	f := strings.ToLower(strings.TrimSpace(a.Format))
	switch {
	case strings.HasPrefix(f, "pcm_") || strings.HasPrefix(f, "adpcm_") || f == "pcm":
		return "pcm"
	case f == "truehd" || a.CodecID == "thd+":
		return "truehd"
	case f == "eac3" || a.CodecID == "ec+3":
		return "eac3"
	default:
		return f
	}
}

func defaultChannelLayout(channels int) string {
	switch channels {
	case 1:
		return "1.0"
	case 2:
		return "2.0"
	case 6:
		return "5.1"
	case 8:
		return "7.1"
	default:
		return ""
	}
}

func populateSubtitleInfo(mi *domain.MediaInfo, streams []ffprobeStream) {
	if len(streams) == 0 {
		return
	}
	subs := make([]domain.SubtitleStream, 0, len(streams))
	for _, s := range streams {
		lang := strings.ToLower(strings.TrimSpace(tagValue(s.Tags, "language")))
		title := strings.TrimSpace(tagValue(s.Tags, "title", "name"))
		subs = append(subs, domain.SubtitleStream{
			Language:        lang,
			Format:          strings.ToLower(strings.TrimSpace(s.CodecName)),
			Title:           title,
			Forced:          s.Disposition["forced"] == 1,
			HearingImpaired: s.Disposition["hearing_impaired"] == 1,
		})
	}
	mi.SubtitleStreams = subs
	mi.Subtitles = collectDistinctLanguages(subs, func(sub domain.SubtitleStream) string {
		return sub.Language
	})
}

func collectDistinctLanguages[T any](items []T, langFn func(T) string) []string {
	seen := make(map[string]struct{}, len(items))
	var out []string
	for _, item := range items {
		lang := strings.ToLower(strings.TrimSpace(langFn(item)))
		if lang == "" || lang == "und" {
			continue
		}
		if _, dup := seen[lang]; dup {
			continue
		}
		seen[lang] = struct{}{}
		out = append(out, lang)
	}
	return out
}

func tagValue(tags map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := tags[k]; ok && strings.TrimSpace(v) != "" {
			return v
		}
		for tk, tv := range tags {
			if strings.EqualFold(tk, k) && strings.TrimSpace(tv) != "" {
				return tv
			}
		}
	}
	return ""
}

func extractStreamBitrate(s ffprobeStream, format ffprobeFormat) int64 {
	if br := parseInt64String(s.BitRate); br > 0 {
		return br
	}
	for k, v := range s.Tags {
		if strings.EqualFold(k, "BPS") || strings.HasPrefix(strings.ToUpper(k), "BPS-") {
			if br := parseInt64String(v); br > 0 {
				return br
			}
		}
	}
	return parseInt64String(format.BitRate)
}

func parseFrameRate(rates ...string) float64 {
	for _, raw := range rates {
		raw = strings.TrimSpace(raw)
		if raw == "" || raw == "0/0" {
			continue
		}
		if numStr, denStr, ok := strings.Cut(raw, "/"); ok {
			num, err1 := strconv.ParseFloat(numStr, 64)
			den, err2 := strconv.ParseFloat(denStr, 64)
			if err1 == nil && err2 == nil && den > 0 && num > 0 {
				return math.Round((num/den)*1000) / 1000
			}
			continue
		}
		if fps, err := strconv.ParseFloat(raw, 64); err == nil && fps > 0 {
			return fps
		}
	}
	return 0
}

func streamDurationSeconds(s ffprobeStream) float64 {
	if d := parseFloatString(s.Duration); d > 0 {
		return d
	}
	if raw := tagValue(s.Tags, "DURATION"); raw != "" {
		if d := parseClockDuration(raw); d > 0 {
			return d
		}
	}
	return 0
}

func parseClockDuration(raw string) float64 {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 3 {
		return parseFloatString(raw)
	}
	hours, err1 := strconv.ParseFloat(parts[0], 64)
	mins, err2 := strconv.ParseFloat(parts[1], 64)
	secs, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0
	}
	return hours*3600 + mins*60 + secs
}

func bestRuntimeSeconds(videoDur, audioDur, formatDur float64) int {
	switch {
	case videoDur > 0:
		return int(math.Round(videoDur))
	case audioDur > 0:
		return int(math.Round(audioDur))
	case formatDur > 0:
		return int(math.Round(formatDur))
	default:
		return 0
	}
}

func parseFloatString(s string) float64 {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

func parseInt64String(s string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return n
}
