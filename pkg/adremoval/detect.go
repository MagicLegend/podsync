package adremoval

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/pkg/errors"

	"github.com/mxpv/podsync/pkg/model"
)

const (
	// Segments separated by a pause at least this long belong to different blocks
	blockPause = 0.6
	blockLimit = 30.0
	// Blocks this close to commercial phrases are classified too, as ads rarely consist of calls to action only
	cueNeighborhood = 60.0
	// Ad blocks further apart than this are separate ad breaks
	runGap = 10.0
	// Uncertain blocks up to this long are removed if confirmed advertising surrounds them
	bridgeLimit     = 8.0
	bridgeThreshold = 0.25
	// Likely but uncertain ads are reported for review, or removed if they are part of a confirmed ad break
	reviewThreshold = 0.5
	minRemoval      = 5.0
	// Longest pause removed together with an ad on each side of it
	maxPadding = 1.0
	// Ads starting or ending this close to the file boundaries extend to the boundary
	edgeSlack = 5.0
	// Removing more than this share of an episode indicates a misbehaving classifier
	maxRemovalRatio = 0.6
	excerptWords    = 90
)

// Small models judge a passage on its own far better than one surrounded by context and hints
const systemPrompt = `You are a strict advertising detector. Answer with one word, YES or NO.`

type classifyFunc func(ctx context.Context, system string, prompts []string) ([]float64, error)

type detectOptions struct {
	threshold float64
	phrases   []string
	// sponsors are community verified SponsorBlock segments
	sponsors []interval
}

type interval struct {
	start, end float64
}

type block struct {
	start, end float64
	text       string
	language   string
	weight     float64
	// probability is negative for blocks that were not classified
	probability float64
}

func (b *block) duration() float64 {
	return b.end - b.start
}

func (b *block) segment(reason string) model.AdSegment {
	return model.AdSegment{
		Start:      round(b.start),
		End:        round(b.end),
		Confidence: round(math.Max(b.probability, 0)),
		Reason:     reason,
		Text:       b.text,
	}
}

type detection struct {
	remove []model.AdSegment
	review []model.AdSegment
}

func round(v float64) float64 {
	return math.Round(v*1000) / 1000
}

func buildBlocks(segments []Segment, phrases []string) []*block {
	var blocks []*block

	for _, segment := range segments {
		var current *block
		if len(blocks) > 0 {
			current = blocks[len(blocks)-1]
		}

		if current == nil || segment.Start-current.end >= blockPause || segment.Language != current.language ||
			segment.End-current.start > blockLimit {
			blocks = append(blocks, &block{
				start: segment.Start, end: segment.End, text: segment.Text, language: segment.Language, probability: -1,
			})
			continue
		}

		current.end = segment.End
		current.text += " " + segment.Text
	}

	for _, b := range blocks {
		_, b.weight = findCues(b.text, phrases)
	}

	return blocks
}

func dominantLanguage(blocks []*block) string {
	totals := map[string]float64{}
	for _, b := range blocks {
		totals[b.language] += b.duration()
	}

	languages := make([]string, 0, len(totals))
	for language := range totals {
		languages = append(languages, language)
	}
	sort.Strings(languages)

	best := ""
	for _, language := range languages {
		if best == "" || totals[language] > totals[best] {
			best = language
		}
	}
	return best
}

func overlap(start, end float64, intervals []interval) float64 {
	total := 0.0
	for _, i := range intervals {
		total += math.Max(0, math.Min(end, i.end)-math.Max(start, i.start))
	}
	return total
}

// candidates selects the blocks of the whole episode that have any indication of being advertising
func candidates(blocks []*block, language string, sponsors []interval) []int {
	var result []int
	for i, b := range blocks {
		// Already decided by SponsorBlock
		if overlap(b.start, b.end, sponsors) > b.duration()*0.8 {
			continue
		}

		candidate := b.weight > 0 || b.language != language
		for j := 0; !candidate && j < len(blocks); j++ {
			other := blocks[j]
			candidate = other.weight > 0 && b.start-other.end < cueNeighborhood && other.start-b.end < cueNeighborhood
		}

		if candidate {
			result = append(result, i)
		}
	}
	return result
}

func excerpt(text string) string {
	words := strings.Fields(text)
	if len(words) > excerptWords {
		words = words[:excerptWords]
	}
	return strings.Join(words, " ")
}

func buildPrompt(b *block) string {
	return fmt.Sprintf("%q\n\nIs this text from a commercial advertisement? Answer YES or NO.", b.text)
}

// adBreaks groups confident blocks into ad breaks and confirms those with commercial evidence.
// A break never spans languages, so evidence of e.g. an English ad can't remove the show around it.
func adBreaks(blocks []*block, options detectOptions) ([]bool, []model.AdSegment) {
	var (
		confirmed = make([]bool, len(blocks))
		review    []model.AdSegment
		isAd      = func(i int) bool { return blocks[i].probability >= options.threshold }
	)

	adjacent := func(i, j int) bool {
		return i >= 0 && j < len(blocks) && blocks[i].language == blocks[j].language &&
			blocks[j].start-blocks[i].end <= runGap
	}

	for i := 0; i < len(blocks); i++ {
		if !isAd(i) || confirmed[i] {
			continue
		}

		first, last := i, i
		for adjacent(last, last+1) {
			next := last + 1
			if blocks[next].probability >= reviewThreshold {
				last = next
				continue
			}
			// Bridge a short doubtful block when confident advertising continues after it
			if blocks[next].probability >= bridgeThreshold && blocks[next].duration() <= bridgeLimit &&
				adjacent(next, next+1) && isAd(next+1) {
				last = next
				continue
			}
			break
		}
		for adjacent(first-1, first) && !confirmed[first-1] && blocks[first-1].probability >= reviewThreshold {
			first--
		}

		evidence := 0.0
		for _, b := range blocks[first : last+1] {
			evidence += b.weight
		}
		// An announcement such as "sponsored by" right next to the break counts, but is not removed with it
		if adjacent(first-1, first) && blocks[first-1].weight >= strongCue {
			evidence += blocks[first-1].weight
		}
		if adjacent(last, last+1) && blocks[last+1].weight >= strongCue {
			evidence += blocks[last+1].weight
		}

		touchesSponsor := overlap(blocks[first].start-runGap, blocks[last].end+runGap, options.sponsors) > 0
		for index := first; index <= last; index++ {
			if evidence >= requiredEvidence || touchesSponsor {
				confirmed[index] = true
			} else if isAd(index) {
				review = append(review, blocks[index].segment("classified as ad without commercial evidence"))
			}
		}
		i = last
	}

	return confirmed, review
}

// detect analyzes a transcript and returns the time ranges to remove from the audio
func detect(ctx context.Context, transcript *Transcript, options detectOptions, classify classifyFunc) (*detection, error) {
	var (
		blocks   = buildBlocks(transcript.Segments, options.phrases)
		language = dominantLanguage(blocks)
		selected = candidates(blocks, language, options.sponsors)
		result   = &detection{}
	)

	if len(selected) > 0 {
		prompts := make([]string, len(selected))
		for i, index := range selected {
			prompts[i] = buildPrompt(blocks[index])
		}

		probabilities, err := classify(ctx, systemPrompt, prompts)
		if err != nil {
			return nil, errors.Wrap(err, "classification failed")
		}
		if len(probabilities) != len(prompts) {
			return nil, errors.Errorf("classifier returned %d results for %d prompts", len(probabilities), len(prompts))
		}
		for i, index := range selected {
			blocks[index].probability = probabilities[i]
		}
	}

	confirmed, review := adBreaks(blocks, options)
	result.review = review

	for i, b := range blocks {
		if !confirmed[i] && b.probability >= reviewThreshold && b.probability < options.threshold {
			result.review = append(result.review, b.segment("confidence below threshold"))
		}
	}
	sort.Slice(result.review, func(i, j int) bool { return result.review[i].Start < result.review[j].Start })

	result.remove = cutRanges(blocks, confirmed, transcript.Duration)

	removed := 0.0
	for _, r := range result.remove {
		removed += r.End - r.Start
	}
	if transcript.Duration > 0 && removed > transcript.Duration*maxRemovalRatio {
		for _, r := range result.remove {
			r.Reason = "implausibly large share of the episode classified as advertising"
			result.review = append(result.review, r)
		}
		result.remove = nil
	}

	for _, s := range options.sponsors {
		result.remove = append(result.remove, model.AdSegment{
			Start: round(s.start), End: round(s.end), Confidence: 1, Reason: "SponsorBlock",
		})
	}
	result.remove = mergeSegments(result.remove, transcript.Duration)

	return result, nil
}

// cutRanges turns confirmed blocks into ranges whose boundaries fall into the surrounding pauses
func cutRanges(blocks []*block, confirmed []bool, duration float64) []model.AdSegment {
	var result []model.AdSegment

	for i := 0; i < len(blocks); i++ {
		if !confirmed[i] {
			continue
		}

		last := i
		for last+1 < len(blocks) && confirmed[last+1] && blocks[last+1].start-blocks[last].end <= runGap {
			last++
		}

		var (
			start      = blocks[i].start
			end        = blocks[last].end
			confidence = 0.0
			texts      []string
		)
		for _, b := range blocks[i : last+1] {
			confidence = math.Max(confidence, b.probability)
			texts = append(texts, b.text)
		}

		if i == 0 && start <= edgeSlack {
			start = 0
		} else {
			previousEnd := 0.0
			if i > 0 {
				previousEnd = blocks[i-1].end
			}
			start -= math.Min(math.Max(start-previousEnd, 0)/2, maxPadding)
		}

		if last == len(blocks)-1 && duration-end <= edgeSlack {
			end = duration
		} else {
			nextStart := duration
			if last+1 < len(blocks) {
				nextStart = blocks[last+1].start
			}
			end += math.Min(math.Max(nextStart-end, 0)/2, maxPadding)
		}

		if end-start >= minRemoval {
			result = append(result, model.AdSegment{
				Start: round(start), End: round(end), Confidence: round(confidence),
				Reason: "advertisement", Text: strings.Join(texts, " "),
			})
		}
		i = last
	}

	return result
}

// mergeSegments sorts, clamps to the audio and joins overlapping ranges
func mergeSegments(segments []model.AdSegment, duration float64) []model.AdSegment {
	sort.Slice(segments, func(i, j int) bool { return segments[i].Start < segments[j].Start })

	var result []model.AdSegment
	for _, s := range segments {
		s.Start = math.Max(s.Start, 0)
		if duration > 0 {
			s.End = math.Min(s.End, round(duration))
		}
		if s.End <= s.Start {
			continue
		}

		if n := len(result); n > 0 && s.Start <= result[n-1].End {
			previous := &result[n-1]
			previous.End = math.Max(previous.End, s.End)
			if !strings.Contains(previous.Reason, s.Reason) {
				previous.Reason += ", " + s.Reason
			}
			previous.Text = strings.TrimSpace(previous.Text + " " + s.Text)
			continue
		}
		result = append(result, s)
	}
	return result
}
