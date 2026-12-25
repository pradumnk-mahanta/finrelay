package jellyfin

import (
	"fmt"
	"path"
	"strings"
)

// MediaInfo holds deterministic, parsed technical metadata extracted from a Jellyfin MediaSource.
type MediaInfo struct {
	Filename          string
	Container         string
	Size              int64
	Bitrate           int64
	DurationSeconds   int64
	Resolution        string
	VideoCodec        string
	BitDepth          int
	HDR               string
	AudioCodecTag     string
	AudioChannels     string
	AudioSummary      string
	AudioLanguages    []string
	SubtitleLanguages []string
	IsWebReady        bool
}

// ParseMediaSource extracts technical metadata across video, audio, and subtitle streams.
func ParseMediaSource(src MediaSource, fallbackName string) MediaInfo {
	info := MediaInfo{
		Filename:  extractBasename(src.Path, src.Name, fallbackName),
		Container: strings.ToUpper(strings.TrimSpace(src.Container)),
		Size:      src.Size,
		Bitrate:   src.Bitrate,
	}
	if src.RunTimeTicks > 0 {
		info.DurationSeconds = src.RunTimeTicks / 10_000_000
	}

	switch strings.ToLower(strings.TrimSpace(src.Container)) {
	case "mp4", "m4v", "webm":
		info.IsWebReady = true
	}

	var (
		hasVideo      bool
		primaryAudio  *MediaStream
		fallbackAudio *MediaStream
		audioSet      = make(map[string]struct{})
		subSet        = make(map[string]struct{})
	)

	for i := range src.MediaStreams {
		s := src.MediaStreams[i]
		switch strings.ToLower(s.Type) {
		case "video":
			// Skip embedded cover-art attachments (e.g., mjpeg/png) in MKV containers.
			if isEmbeddedImageCodec(s.Codec) {
				continue
			}
			if !hasVideo {
				hasVideo = true
				info.Resolution = detectResolution(s.Width, s.Height)
				info.VideoCodec = normalizeVideoCodec(s.Codec)
				info.BitDepth = s.BitDepth
				info.HDR = detectHDR(s)
				if info.Bitrate == 0 && s.BitRate > 0 {
					info.Bitrate = s.BitRate
				}
			}
		case "audio":
			if fallbackAudio == nil {
				fallbackAudio = &src.MediaStreams[i]
			}
			if primaryAudio == nil && s.IsDefault {
				primaryAudio = &src.MediaStreams[i]
			}
			if lang := NormalizeLangISO6392(s.Language, s.DisplayLanguage); lang != "und" {
				if _, seen := audioSet[lang]; !seen {
					audioSet[lang] = struct{}{}
					info.AudioLanguages = append(info.AudioLanguages, lang)
				}
			}
		case "subtitle":
			if _, ok := NormalizeSubtitleCodec(s.Codec); !ok {
				continue
			}
			if lang := NormalizeLangISO6392(s.Language, s.DisplayLanguage, s.Title); lang != "und" {
				if _, seen := subSet[lang]; !seen {
					subSet[lang] = struct{}{}
					info.SubtitleLanguages = append(info.SubtitleLanguages, lang)
				}
			}
		}
	}

	if primaryAudio == nil {
		primaryAudio = fallbackAudio
	}
	if primaryAudio != nil {
		info.AudioCodecTag = normalizeAudioCodec(primaryAudio.Codec, primaryAudio.Profile, primaryAudio.DisplayTitle)
		info.AudioChannels = normalizeChannelLayout(primaryAudio.Channels, primaryAudio.ChannelLayout)
		info.AudioSummary = formatAudioSummary(*primaryAudio)
	}

	return info
}

func isEmbeddedImageCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "mjpeg", "png", "bmp", "gif", "webp", "tiff":
		return true
	default:
		return false
	}
}

func extractBasename(rawPath, srcName, fallback string) string {
	for _, candidate := range []string{rawPath, srcName, fallback} {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			continue
		}
		// Normalize Windows backslashes so path.Base handles both Linux and Windows Jellyfin paths.
		normalized := strings.ReplaceAll(trimmed, `\`, "/")
		base := path.Base(normalized)
		if base != "" && base != "." && base != "/" {
			return base
		}
	}
	return "video"
}

func detectResolution(width, height int) string {
	switch {
	case width >= 3600 || height >= 1900:
		return "2160p"
	case width >= 2400 || height >= 1300:
		return "1440p"
	case width >= 1800 || height >= 950:
		return "1080p"
	case width >= 1200 || height >= 680:
		return "720p"
	case width >= 700 || height >= 450:
		return "480p"
	case height > 0:
		return fmt.Sprintf("%dp", height)
	default:
		return ""
	}
}

func normalizeVideoCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "hevc", "h265", "x265":
		return "HEVC"
	case "h264", "avc", "x264":
		return "H.264"
	case "av1":
		return "AV1"
	case "vp9":
		return "VP9"
	case "vc1", "vc-1":
		return "VC-1"
	case "mpeg2video", "mpeg2":
		return "MPEG-2"
	case "mpeg4":
		return "MPEG-4"
	case "":
		return ""
	default:
		return strings.ToUpper(strings.TrimSpace(codec))
	}
}

func detectHDR(s MediaStream) string {
	vrt := strings.ToUpper(strings.TrimSpace(s.VideoRangeType))
	vr := strings.ToUpper(strings.TrimSpace(s.VideoRange))
	ct := strings.ToLower(strings.TrimSpace(s.ColorTransfer))
	dovi := s.VideoDoViTitle != "" || s.DvProfile > 0 || strings.Contains(vrt, "DOVI")

	hasHDR10Plus := strings.Contains(vrt, "HDR10PLUS") || strings.Contains(vrt, "HDR10+")
	hasHDR10 := !hasHDR10Plus && (strings.Contains(vrt, "HDR10") || ct == "smpte2084")
	hasHLG := strings.Contains(vrt, "HLG") || ct == "arib-std-b67"

	switch {
	case dovi && hasHDR10Plus:
		return "DV HDR10+"
	case dovi && hasHDR10:
		return "DV HDR10"
	case dovi:
		return "DV"
	case hasHDR10Plus:
		return "HDR10+"
	case hasHDR10:
		return "HDR10"
	case hasHLG:
		return "HLG"
	case vr == "HDR" || vrt == "HDR":
		return "HDR"
	default:
		return ""
	}
}

func formatAudioSummary(s MediaStream) string {
	codec := normalizeAudioCodec(s.Codec, s.Profile, s.DisplayTitle)
	layout := normalizeChannelLayout(s.Channels, s.ChannelLayout)
	switch {
	case codec != "" && layout != "":
		return codec + " " + layout
	case codec != "":
		return codec
	default:
		return layout
	}
}

func normalizeAudioCodec(codec, profile, displayTitle string) string {
	c := strings.ToLower(strings.TrimSpace(codec))
	p := strings.ToLower(strings.TrimSpace(profile))
	dt := strings.ToLower(strings.TrimSpace(displayTitle))
	isAtmos := strings.Contains(p, "atmos") || strings.Contains(dt, "atmos")

	switch c {
	case "truehd":
		if isAtmos {
			return "TrueHD Atmos"
		}
		return "TrueHD"
	case "eac3", "ec-3":
		if isAtmos {
			return "EAC3 Atmos"
		}
		return "EAC3"
	case "ac3":
		return "AC3"
	case "dca", "dts":
		switch {
		case strings.Contains(p, "dts:x") || strings.Contains(dt, "dts:x"):
			return "DTS:X"
		case strings.Contains(p, "ma") || strings.Contains(dt, "dts-hd ma"):
			return "DTS-HD MA"
		case strings.Contains(p, "hd") || strings.Contains(dt, "dts-hd"):
			return "DTS-HD"
		default:
			return "DTS"
		}
	case "aac":
		return "AAC"
	case "flac":
		return "FLAC"
	case "opus":
		return "Opus"
	case "mp3":
		return "MP3"
	case "pcm", "pcm_s16le", "pcm_s24le":
		return "PCM"
	case "":
		return ""
	default:
		return strings.ToUpper(c)
	}
}

func normalizeChannelLayout(channels int, layout string) string {
	switch channels {
	case 8:
		return "7.1"
	case 6:
		return "5.1"
	case 3:
		return "2.1"
	case 2:
		return "2.0"
	case 1:
		return "1.0"
	}
	trimmed := strings.TrimSpace(layout)
	if trimmed == "stereo" {
		return "2.0"
	}
	if trimmed == "mono" {
		return "1.0"
	}
	return trimmed
}

// FormatBytes renders a byte count in human-readable binary/decimal units.
func FormatBytes(bytes int64) string {
	if bytes <= 0 {
		return ""
	}
	const (
		kb = 1024.0
		mb = kb * 1024
		gb = mb * 1024
	)
	b := float64(bytes)
	switch {
	case b >= gb:
		return fmt.Sprintf("%.2f GB", b/gb)
	case b >= mb:
		return fmt.Sprintf("%.1f MB", b/mb)
	case b >= kb:
		return fmt.Sprintf("%.0f KB", b/kb)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// FormatBitrate renders bits per second as Mbps (or kbps for low bitrates).
func FormatBitrate(bps int64) string {
	if bps <= 0 {
		return ""
	}
	if bps >= 1_000_000 {
		return fmt.Sprintf("%.1f Mbps", float64(bps)/1_000_000.0)
	}
	return fmt.Sprintf("%d kbps", bps/1000)
}

// FormatDuration renders a runtime in seconds as "2h 16m" or "42m".
func FormatDuration(seconds int64) string {
	if seconds <= 0 {
		return ""
	}
	hours := seconds / 3600
	mins := (seconds % 3600) / 60
	if hours > 0 {
		return fmt.Sprintf("%dh %dm", hours, mins)
	}
	if mins > 0 {
		return fmt.Sprintf("%dm", mins)
	}
	return fmt.Sprintf("%ds", seconds)
}
