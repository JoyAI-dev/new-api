package service

import (
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/relaykit/dto"
)

// AudioFact is a per-unit billing fact extracted from an upstream audio
// response: either a duration in seconds (ASR / dictate-polish) or a
// character count (TTS).
type AudioFact struct {
	Kind  string  // PerUnitAudioSeconds | PerUnitCharacters
	Units float64 // seconds, or Unicode code points
}

// ExtractAudioFact extracts per-unit audio billing facts, in priority
// order: the X-Audio-Duration / X-Characters response headers set by the
// shim or gateway, then usage.audio_tokens (seconds for ASR, characters
// for a TTS request with input), then, for TTS, the number of Unicode
// code points in the request input. ok=false means no fact is available
// and the caller should fall back to ratio-based audio billing.
func ExtractAudioFact(resp *http.Response, usage *dto.Usage, req *dto.AudioRequest) (AudioFact, bool) {
	if resp != nil {
		if raw := strings.TrimSpace(resp.Header.Get("X-Audio-Duration")); raw != "" {
			if seconds, err := strconv.ParseFloat(raw, 64); err == nil && seconds >= 0 {
				return AudioFact{Kind: PerUnitAudioSeconds, Units: seconds}, true
			}
		}
		if raw := strings.TrimSpace(resp.Header.Get("X-Characters")); raw != "" {
			if characters, err := strconv.ParseFloat(raw, 64); err == nil && characters >= 0 {
				return AudioFact{Kind: PerUnitCharacters, Units: characters}, true
			}
		}
	}
	if usage != nil {
		audioTokens := usage.PromptTokensDetails.AudioTokens
		if usage.CompletionTokenDetails.AudioTokens > audioTokens {
			audioTokens = usage.CompletionTokenDetails.AudioTokens
		}
		if audioTokens > 0 {
			if req != nil && req.Input != "" {
				return AudioFact{Kind: PerUnitCharacters, Units: float64(audioTokens)}, true
			}
			return AudioFact{Kind: PerUnitAudioSeconds, Units: float64(audioTokens)}, true
		}
	}
	if req != nil && req.Input != "" {
		return AudioFact{Kind: PerUnitCharacters, Units: float64(utf8.RuneCountInString(req.Input))}, true
	}
	return AudioFact{}, false
}
