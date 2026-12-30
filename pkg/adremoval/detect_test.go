package adremoval

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func speech(start, end float64, language, text string) Segment {
	return Segment{Start: start, End: end, Language: language, Text: text}
}

// scripted answers with the probability of the first marker found in the TARGET passage
func scripted(t *testing.T, answers map[string]float64) classifyFunc {
	return func(_ context.Context, _ string, prompts []string) ([]float64, error) {
		result := make([]float64, len(prompts))
		for i, prompt := range prompts {
			target, _, found := strings.Cut(prompt, "\n")
			require.True(t, found)
			result[i] = 0.01
			for marker, probability := range answers {
				if strings.Contains(target, marker) {
					result[i] = probability
				}
			}
		}
		return result, nil
	}
}

func dutchEpisode() *Transcript {
	return &Transcript{Duration: 600, Segments: []Segment{
		speech(0.5, 14, "en", "Switch to Mint Mobile and get unlimited wireless for $15 a month."),
		speech(14.3, 29, "en", "New customers only, terms apply. Visit mintmobile.com slash switch."),
		speech(31, 55, "nl", "Welkom bij de show, vandaag praten we over de verkiezingen."),
		speech(57, 80, "nl", "De president zei gisteren het volgende over de tarieven."),
		speech(81, 105, "en", "We will impose tariffs and our country is going to be rich again."),
		speech(106, 200, "nl", "Dat is nogal een uitspraak, laten we dat eens bekijken."),
		speech(302, 320, "en", "Imagine a helper that plans your week and writes your emails."),
		speech(320.2, 332, "en", "Try ChatGPT today. Download the app now."),
		speech(334, 500, "nl", "Terug naar het onderwerp van vandaag."),
		speech(560, 572, "nl", "Tot de volgende keer, bedankt voor het luisteren."),
		speech(574, 598, "en", "Sell your car the easy way. Get your offer at carvana.com today."),
	}}
}

func TestDetectRemovesPreMidAndPostRolls(t *testing.T) {
	found, err := detect(context.Background(), dutchEpisode(), detectOptions{threshold: 0.9}, scripted(t, map[string]float64{
		"Mint Mobile": 0.99, "mintmobile.com": 0.99, "Imagine a helper": 0.97, "carvana": 0.98,
	}))
	require.NoError(t, err)
	require.Len(t, found.remove, 3)

	// pre-roll extends to the start, post-roll to the end, boundaries fall into pauses
	assert.EqualValues(t, 0, found.remove[0].Start)
	assert.InDelta(t, 30, found.remove[0].End, 0.01)
	assert.InDelta(t, 301, found.remove[1].Start, 0.01)
	assert.InDelta(t, 333, found.remove[1].End, 0.01)
	assert.InDelta(t, 573, found.remove[2].Start, 0.01)
	assert.EqualValues(t, 600, found.remove[2].End)
}

func TestDetectNeverRemovesEnglishWithoutCommercialEvidence(t *testing.T) {
	// Even a classifier that is certain can't remove a quote without commercial language
	found, err := detect(context.Background(), dutchEpisode(), detectOptions{threshold: 0.9}, scripted(t, map[string]float64{
		"tariffs": 1,
	}))
	require.NoError(t, err)
	assert.Empty(t, found.remove)
	require.Len(t, found.review, 1)
	assert.Contains(t, found.review[0].Text, "tariffs")
}

func TestDetectPreservesAmbiguousSegments(t *testing.T) {
	found, err := detect(context.Background(), dutchEpisode(), detectOptions{threshold: 0.9}, scripted(t, map[string]float64{
		"carvana": 0.7,
	}))
	require.NoError(t, err)
	assert.Empty(t, found.remove)
	require.Len(t, found.review, 1)
	assert.Equal(t, "confidence below threshold", found.review[0].Reason)
}

func TestDetectDoesNotAskAboutUnrelatedContent(t *testing.T) {
	transcript := &Transcript{Duration: 100, Segments: []Segment{speech(0, 50, "nl", "Gewoon een gesprek.")}}
	found, err := detect(context.Background(), transcript, detectOptions{threshold: 0.9},
		func(context.Context, string, []string) ([]float64, error) {
			t.Fatal("classifier must not be called")
			return nil, nil
		})
	require.NoError(t, err)
	assert.Empty(t, found.remove)
}

func TestDetectUsesConfiguredPhrases(t *testing.T) {
	transcript := &Transcript{Duration: 200, Segments: []Segment{
		speech(0, 80, "nl", "Gewoon een gesprek."),
		speech(90, 110, "en", "Acme makes mornings better."),
		speech(120, 200, "nl", "En verder met het gesprek."),
	}}
	classify := scripted(t, map[string]float64{"Acme": 0.99})

	found, err := detect(context.Background(), transcript, detectOptions{threshold: 0.9}, classify)
	require.NoError(t, err)
	assert.Empty(t, found.remove)

	found, err = detect(context.Background(), transcript, detectOptions{threshold: 0.9, phrases: []string{"acme"}}, classify)
	require.NoError(t, err)
	assert.Len(t, found.remove, 1)
}

func TestDetectAppliesSponsorBlockAndRejectsImplausibleResults(t *testing.T) {
	transcript := &Transcript{Duration: 100, Segments: []Segment{speech(0, 98, "en", "Use promo code PODCAST.")}}
	found, err := detect(context.Background(), transcript,
		detectOptions{threshold: 0.9, sponsors: []interval{{start: 10, end: 20}}},
		scripted(t, map[string]float64{"promo": 1}))
	require.NoError(t, err)

	require.Len(t, found.remove, 1)
	assert.EqualValues(t, 10, found.remove[0].Start)
	assert.EqualValues(t, 20, found.remove[0].End)
	require.NotEmpty(t, found.review)
	assert.Contains(t, found.review[0].Reason, "implausibly")
}

func TestDetectDoesNotCarryEvidenceAcrossLanguages(t *testing.T) {
	transcript := &Transcript{Duration: 200, Segments: []Segment{
		speech(0, 80, "nl", "Gewoon een gesprek."),
		speech(80.2, 90, "nl", "En dat was het voor vandaag."),
		speech(90.2, 110, "en", "Get your offer at carvana.com slash sell today."),
	}}
	found, err := detect(context.Background(), transcript, detectOptions{threshold: 0.9}, scripted(t, map[string]float64{
		"vandaag": 0.95, "carvana": 0.99,
	}))
	require.NoError(t, err)

	require.Len(t, found.remove, 1)
	assert.InDelta(t, 90.1, found.remove[0].Start, 0.01)
	require.Len(t, found.review, 1)
	assert.Contains(t, found.review[0].Text, "vandaag")
}

func TestDetectGrowsAdBreaksOverLikelyNeighbors(t *testing.T) {
	transcript := &Transcript{Duration: 200, Segments: []Segment{
		speech(0, 60, "en", "Welcome to the show."),
		speech(61, 70, "en", "This episode is sponsored by Acme."),
		speech(71, 80, "en", "Acme makes mornings better."),
		speech(81, 90, "en", "Use promo code SHOW."),
		speech(91, 93, "en", "We even deliver."),
		speech(94, 100, "en", "Acme, real magic."),
		speech(101, 200, "en", "Back to the news."),
	}}
	found, err := detect(context.Background(), transcript, detectOptions{threshold: 0.9}, scripted(t, map[string]float64{
		"sponsored by": 0.1, "mornings": 0.6, "promo code": 0.99, "deliver": 0.3, "magic": 0.95,
	}))
	require.NoError(t, err)

	require.Len(t, found.remove, 1)
	assert.InDelta(t, 70.5, found.remove[0].Start, 0.01)
	assert.InDelta(t, 100.5, found.remove[0].End, 0.01)
}
