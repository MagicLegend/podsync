package adremoval

import (
	"regexp"
	"strings"
)

// A run of segments needs this much commercial evidence before it can be removed
const requiredEvidence = 1.0

const (
	strongCue = 1.0
	weakCue   = 0.5
)

type cue struct {
	pattern *regexp.Regexp
	weight  float64
}

func cues(weight float64, patterns ...string) []cue {
	result := make([]cue, 0, len(patterns))
	for _, pattern := range patterns {
		result = append(result, cue{pattern: regexp.MustCompile(`(?i)` + pattern), weight: weight})
	}
	return result
}

// Offers and calls to action. Brand names are deliberately absent: talking about a company is not advertising.
var builtinCues = append(append(cues(strongCue,
	// English
	`\bpromo ?code\b`, `\b(use|enter|with) (the |my |our )?code\b`, `\b\d+ ?(%|percent) off\b`,
	`\bfree (trial|shipping|delivery|month)\b`, `\b(start|try)( it| now)? (for )?free\b`, `\bsign ?up (today|now|for free|at)\b`,
	`\b(visit|go to|head( over)? to)\b.{0,40}(\.com|\bdot com\b|\bslash\b)`, `\b(terms|restrictions|conditions|fees) (and conditions )?apply\b`,
	`\blimited[- ]time\b`, `\b(order|shop|buy|apply|call|subscribe|enroll) (now|today|yours)\b`, `\b(get|start)( started)? (today|now)\b`,
	`\bdownload\b.{0,30}\b(app|today|now)\b`, `\bmoney[- ]back\b`, `\b(sponsored|brought to you) by\b`, `\b(today's|our) sponsor\b`,
	`\bask your (doctor|healthcare provider)\b`, `\bside effects\b`, `\bsee (our )?(website|site|store|app)? ?for (full )?(details|terms)\b`,
	`\bmember fdic\b`, `\bnew (customers?|subscribers?|members?)\b`, `\bexclusive (offer|deal)\b`, `\b(sell|buy|finance) your (next )?car\b`,
	`\bswitch (to .{0,30})?(today|now)\b`,
	`(\bdot com|\.com) ?(slash\b|/)`, `\bswitch and save\b`, `\bget (a|your) (free )?quote\b`, `\bsavings (are )?not guaranteed\b`,
	`\bdollar[- ]a?[- ]?(month[- ])?trial\b`, `\bavailable (now )?(at|in stores)\b`,
	// Dutch
	`\bkortingscode\b`, `\bgesponsord\b`, `\bmogelijk gemaakt door\b`, `\b(onze|de) sponsor\b`, `\bga (nu )?naar\b.{0,40}(\.nl|\.com|\bpunt\b)`,
	`\bgratis (proef\w*|uitproberen|bezorg\w*|verzend\w*)\b`, `\bprobeer\b.{0,30}\bgratis\b`, `\b(bestel|koop|boek) (nu|vandaag)\b`,
	`\bdownload (nu )?de\b.{0,20}\bapp\b`, `\bmeld je (nu )?aan\b`, `\bactievoorwaarden\b`,
),
	cues(weakCue,
		`\b[\w-]+\.(com|nl)\b`, `\b(dot|punt) (com|nl)\b`, `[$€] ?\d+`, `\b\d+ (dollars|bucks|euro)\b`, `\b(a|per) (month|maand)\b`,
		`\bsign ?up\b`, `\bkorting\b`, `\bintroducing\b`, `\bthe all[- ]new\b`, `\b(save|saving) (up to|big|money)\b`,
		`\b(with|at) [\w']+( [\w']+)?, you (can|get)\b`,
	)...),
	cues(weakCue, `\b(try|get|visit) [\w']+ (today|now)\b`)...)

// findCues returns the matched commercial phrases and their total weight
func findCues(text string, extra []string) ([]string, float64) {
	var (
		found  []string
		weight float64
	)

	for _, cue := range builtinCues {
		if match := cue.pattern.FindString(text); match != "" {
			found = append(found, match)
			weight += cue.weight
		}
	}

	lower := strings.ToLower(text)
	for _, phrase := range extra {
		phrase = strings.ToLower(strings.TrimSpace(phrase))
		if phrase != "" && strings.Contains(lower, phrase) {
			found = append(found, phrase)
			weight += strongCue
		}
	}

	return found, weight
}
