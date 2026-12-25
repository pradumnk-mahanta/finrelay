package jellyfin

import "strings"

// iso6392Map maps ISO-639-1 2-letter codes, common ISO-639-2/B aliases, and English
// language names to canonical 3-letter ISO-639-2 codes expected by Stremio.
var iso6392Map = map[string]string{
	"ar": "ara", "ara": "ara", "arabic": "ara",
	"bg": "bul", "bul": "bul", "bulgarian": "bul",
	"bn": "ben", "ben": "ben", "bengali": "ben",
	"ca": "cat", "cat": "cat", "catalan": "cat",
	"cs": "cze", "ces": "cze", "cze": "cze", "czech": "cze",
	"da": "dan", "dan": "dan", "danish": "dan",
	"de": "ger", "deu": "ger", "ger": "ger", "german": "ger", "deutsch": "ger",
	"el": "gre", "ell": "gre", "gre": "gre", "greek": "gre",
	"en": "eng", "eng": "eng", "english": "eng",
	"es": "spa", "spa": "spa", "spanish": "spa", "espanol": "spa", "español": "spa",
	"et": "est", "est": "est", "estonian": "est",
	"fa": "per", "fas": "per", "per": "per", "persian": "per", "farsi": "per",
	"fi": "fin", "fin": "fin", "finnish": "fin",
	"fr": "fre", "fra": "fre", "fre": "fre", "french": "fre", "francais": "fre", "français": "fre",
	"he": "heb", "heb": "heb", "hebrew": "heb",
	"hi": "hin", "hin": "hin", "hindi": "hin",
	"hr": "hrv", "hrv": "hrv", "croatian": "hrv",
	"hu": "hun", "hun": "hun", "hungarian": "hun",
	"id": "ind", "ind": "ind", "indonesian": "ind",
	"is": "ice", "isl": "ice", "ice": "ice", "icelandic": "ice",
	"it": "ita", "ita": "ita", "italian": "ita",
	"ja": "jpn", "jpn": "jpn", "japanese": "jpn",
	"ko": "kor", "kor": "kor", "korean": "kor",
	"lt": "lit", "lit": "lit", "lithuanian": "lit",
	"lv": "lav", "lav": "lav", "latvian": "lav",
	"ms": "may", "msa": "may", "may": "may", "malay": "may",
	"nb": "nob", "nob": "nob", "nn": "nno", "nno": "nno",
	"nl": "dut", "nld": "dut", "dut": "dut", "dutch": "dut",
	"no": "nor", "nor": "nor", "norwegian": "nor",
	"pl": "pol", "pol": "pol", "polish": "pol",
	"pt": "por", "por": "por", "pob": "por", "portuguese": "por", "brazilian": "por",
	"ro": "rum", "ron": "rum", "rum": "rum", "romanian": "rum",
	"ru": "rus", "rus": "rus", "russian": "rus",
	"sk": "slo", "slk": "slo", "slo": "slo", "slovak": "slo",
	"sl": "slv", "slv": "slv", "slovenian": "slv",
	"sr": "srp", "srp": "srp", "serbian": "srp",
	"sv": "swe", "swe": "swe", "swedish": "swe",
	"ta": "tam", "tam": "tam", "tamil": "tam",
	"te": "tel", "tel": "tel", "telugu": "tel",
	"th": "tha", "tha": "tha", "thai": "tha",
	"tr": "tur", "tur": "tur", "turkish": "tur",
	"uk": "ukr", "ukr": "ukr", "ukrainian": "ukr",
	"ur": "urd", "urd": "urd", "urdu": "urd",
	"vi": "vie", "vie": "vie", "vietnamese": "vie",
	"zh": "chi", "zho": "chi", "chi": "chi", "chinese": "chi", "mandarin": "chi", "cantonese": "chi",
}

// NormalizeLangISO6392 inspects candidate Jellyfin language strings (Language, DisplayLanguage, Title)
// and returns a canonical 3-letter ISO-639-2 code, defaulting to "und".
func NormalizeLangISO6392(candidates ...string) string {
	for _, raw := range candidates {
		val := strings.ToLower(strings.TrimSpace(raw))
		if val == "" {
			continue
		}
		if code, ok := iso6392Map[val]; ok {
			return code
		}
		// Handle BCP-47 tags like "en-US" or "pt-BR".
		if base, _, hasRegion := strings.Cut(val, "-"); hasRegion {
			if code, ok := iso6392Map[base]; ok {
				return code
			}
		}
		if base, _, hasRegion := strings.Cut(val, "_"); hasRegion {
			if code, ok := iso6392Map[base]; ok {
				return code
			}
		}
		// Scan individual tokens inside freeform titles (e.g., "English (SDH)").
		for _, tok := range strings.FieldsFunc(val, func(r rune) bool {
			return r == ' ' || r == '(' || r == ')' || r == '[' || r == ']' || r == '/' || r == '-' || r == '_'
		}) {
			if code, ok := iso6392Map[tok]; ok {
				return code
			}
		}
		// Preserve an already-valid 3-letter ASCII code if supplied directly.
		if len(val) == 3 && isASCIIAlpha(val) {
			return val
		}
	}
	return "und"
}

// NormalizeSubtitleCodec filters Jellyfin subtitle codecs to text formats Stremio plays
// and maps them to proxy-allowlisted extensions ("srt" or "vtt"). Jellyfin converts text
// ass/ssa/mov_text tracks to .srt on demand; ambiguous .sub (often bitmap VobSub) and
// explicit bitmap formats (pgssub, dvdsub, dvbsub, etc.) are excluded.
func NormalizeSubtitleCodec(codec string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "vtt", "webvtt":
		return "vtt", true
	case "srt", "subrip", "ass", "ssa", "mov_text":
		return "srt", true
	default:
		return "", false
	}
}

type langMeta struct {
	name string
	flag string
}

// iso6392Display maps canonical 3-letter ISO-639-2 codes to English display names and
// unambiguous regional-indicator flag emojis recognized by AIOStreams' StreamParser.
var iso6392Display = map[string]langMeta{
	"ara": {name: "Arabic", flag: "🇸🇦"},
	"ben": {name: "Bengali", flag: "🇧🇩"},
	"bul": {name: "Bulgarian", flag: "🇧🇬"},
	"cat": {name: "Catalan"},
	"chi": {name: "Chinese", flag: "🇨🇳"},
	"cze": {name: "Czech", flag: "🇨🇿"},
	"dan": {name: "Danish", flag: "🇩🇰"},
	"dut": {name: "Dutch", flag: "🇳🇱"},
	"eng": {name: "English", flag: "🇬🇧"},
	"est": {name: "Estonian", flag: "🇪🇪"},
	"fin": {name: "Finnish", flag: "🇫🇮"},
	"fre": {name: "French", flag: "🇫🇷"},
	"ger": {name: "German", flag: "🇩🇪"},
	"gre": {name: "Greek", flag: "🇬🇷"},
	"heb": {name: "Hebrew", flag: "🇮🇱"},
	"hin": {name: "Hindi", flag: "🇮🇳"},
	"hrv": {name: "Croatian", flag: "🇭🇷"},
	"hun": {name: "Hungarian", flag: "🇭🇺"},
	"ice": {name: "Icelandic", flag: "🇮🇸"},
	"ind": {name: "Indonesian", flag: "🇮🇩"},
	"ita": {name: "Italian", flag: "🇮🇹"},
	"jpn": {name: "Japanese", flag: "🇯🇵"},
	"kor": {name: "Korean", flag: "🇰🇷"},
	"lav": {name: "Latvian", flag: "🇱🇻"},
	"lit": {name: "Lithuanian", flag: "🇱🇹"},
	"may": {name: "Malay", flag: "🇲🇾"},
	"nob": {name: "Norwegian", flag: "🇳🇴"},
	"nno": {name: "Norwegian", flag: "🇳🇴"},
	"nor": {name: "Norwegian", flag: "🇳🇴"},
	"per": {name: "Persian", flag: "🇮🇷"},
	"pol": {name: "Polish", flag: "🇵🇱"},
	"por": {name: "Portuguese", flag: "🇵🇹"},
	"rum": {name: "Romanian", flag: "🇷🇴"},
	"rus": {name: "Russian", flag: "🇷🇺"},
	"slo": {name: "Slovak", flag: "🇸🇰"},
	"slv": {name: "Slovenian", flag: "🇸🇮"},
	"spa": {name: "Spanish", flag: "🇪🇸"},
	"srp": {name: "Serbian", flag: "🇷🇸"},
	"swe": {name: "Swedish", flag: "🇸🇪"},
	"tam": {name: "Tamil"},
	"tel": {name: "Telugu"},
	"tha": {name: "Thai", flag: "🇹🇭"},
	"tur": {name: "Turkish", flag: "🇹🇷"},
	"ukr": {name: "Ukrainian", flag: "🇺🇦"},
	"urd": {name: "Urdu", flag: "🇵🇰"},
	"vie": {name: "Vietnamese", flag: "🇻🇳"},
}

// LanguageDisplayName returns a human-readable English name for an ISO-639-2 code.
func LanguageDisplayName(code string) string {
	if m, ok := iso6392Display[strings.ToLower(strings.TrimSpace(code))]; ok {
		return m.name
	}
	return strings.ToUpper(strings.TrimSpace(code))
}

// LanguageFlag returns an unambiguous flag emoji for an ISO-639-2 code, or "" if none.
func LanguageFlag(code string) string {
	if m, ok := iso6392Display[strings.ToLower(strings.TrimSpace(code))]; ok {
		return m.flag
	}
	return ""
}

// FormatLanguageLabel formats an ISO-639-2 code as "<flag> <Name>" (or "<Name>" when unflagged).
func FormatLanguageLabel(code string) string {
	name := LanguageDisplayName(code)
	if flag := LanguageFlag(code); flag != "" {
		return flag + " " + name
	}
	return name
}

func isASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}
