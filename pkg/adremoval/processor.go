// Package adremoval detects and removes advertisements from podcast audio using local AI models.
package adremoval

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/mxpv/podsync/pkg/feed"
	"github.com/mxpv/podsync/pkg/model"
)

// ErrUnsupported is returned for files that can't be processed no matter how often it is attempted
var ErrUnsupported = errors.New("advertisement removal supports audio files only")

// Result describes the file that should be published
type Result struct {
	// Path is the input file if nothing was removed
	Path string
	// Duration of the file at Path, in seconds
	Duration float64
	// OriginalDuration of the input, in seconds
	OriginalDuration float64
	Removed          []model.AdSegment
	Review           []model.AdSegment
}

type sponsorSource interface {
	segments(ctx context.Context, videoID string, duration float64) ([]interval, error)
}

type Processor struct {
	inference Inference
	sponsors  sponsorSource
}

// New creates a processor, a nil inference uses the local Python worker
func New(inference Inference) *Processor {
	if inference == nil {
		inference = pythonWorker{}
	}
	return &Processor{inference: inference, sponsors: newSponsorBlock()}
}

// Duration returns the actual duration of a media file in seconds
func (p *Processor) Duration(ctx context.Context, path string) (float64, error) {
	info, err := probe(ctx, path)
	if err != nil {
		return 0, err
	}
	return info.duration, nil
}

// Process analyzes input and, if it contains advertisements, writes a cut copy into workDir
func (p *Processor) Process(ctx context.Context, feedConfig *feed.Config, episode *model.Episode, input, workDir string) (*Result, error) {
	cfg := feedConfig.AdRemoval
	logger := log.WithFields(log.Fields{"feed_id": feedConfig.ID, "episode_id": episode.ID})

	info, err := probe(ctx, input)
	if err != nil {
		return nil, errors.Wrap(err, "failed to inspect downloaded file")
	}
	if info.hasVideo {
		return nil, ErrUnsupported
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.Timeout)*time.Minute)
	defer cancel()

	if err := os.MkdirAll(cfg.CacheDir, 0o755); err != nil {
		return nil, errors.Wrap(err, "failed to create model cache directory")
	}

	var sponsors []interval
	if cfg.UseSponsorBlock() && isYouTube(episode.VideoURL) {
		sponsors, err = p.sponsors.segments(ctx, episode.ID, info.duration)
		if err != nil {
			logger.WithError(err).Warn("SponsorBlock is unavailable, continuing without it")
		}
	}

	logger.Info("transcribing episode")
	transcript, err := p.inference.Transcribe(ctx, cfg, input)
	if err != nil {
		return nil, errors.Wrap(err, "transcription failed")
	}
	transcript.Duration = info.duration

	logger.Info("detecting advertisements")
	options := detectOptions{threshold: cfg.ConfidenceThreshold, phrases: cfg.CommercialPhrases, sponsors: sponsors}
	found, err := detect(ctx, transcript, options, func(ctx context.Context, system string, prompts []string) ([]float64, error) {
		return p.inference.Classify(ctx, cfg, system, prompts)
	})
	if err != nil {
		return nil, err
	}

	for _, s := range found.review {
		logger.Warnf("kept possible advertisement for review at %s-%s (%.2f, %s): %s",
			timestamp(s.Start), timestamp(s.End), s.Confidence, s.Reason, excerpt(s.Text))
	}

	result := &Result{
		Path:             input,
		Duration:         info.duration,
		OriginalDuration: info.duration,
		Removed:          found.remove,
		Review:           found.review,
	}

	if len(found.remove) > 0 {
		for _, s := range found.remove {
			logger.Infof("removing advertisement at %s-%s (%.2f, %s)", timestamp(s.Start), timestamp(s.End), s.Confidence, s.Reason)
		}

		output := filepath.Join(workDir, "clean"+strings.ToLower(filepath.Ext(input)))
		if err := cut(ctx, input, output, info, found.remove); err != nil {
			return nil, errors.Wrap(err, "failed to remove advertisements")
		}

		cleaned, err := probe(ctx, output)
		if err != nil {
			return nil, errors.Wrap(err, "failed to verify cut file")
		}

		expected := 0.0
		for _, k := range keptRanges(found.remove, info.duration) {
			expected += k.end - k.start
		}
		if cleaned.codec != info.codec || math.Abs(cleaned.duration-expected) > 1+0.1*float64(len(found.remove)) {
			return nil, errors.Errorf("cut file is invalid: expected %.1fs of %s, got %.1fs of %s",
				expected, info.codec, cleaned.duration, cleaned.codec)
		}

		result.Path = output
		result.Duration = cleaned.duration
	} else {
		logger.Info("no advertisements found")
	}

	if err := writeReport(cfg.CacheDir, feedConfig.ID, episode, transcript, result); err != nil {
		logger.WithError(err).Warn("failed to write analysis report")
	}

	return result, nil
}

func isYouTube(videoURL string) bool {
	return strings.Contains(videoURL, "youtube.com/") || strings.Contains(videoURL, "youtu.be/")
}

func timestamp(seconds float64) string {
	return (time.Duration(seconds*1000) * time.Millisecond).String()
}

// writeReport keeps the transcript and decisions for reviewing what was (not) removed
func writeReport(cacheDir, feedID string, episode *model.Episode, transcript *Transcript, result *Result) error {
	dir := filepath.Join(cacheDir, "reports", filepath.Base(feedID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	data, err := json.MarshalIndent(map[string]interface{}{
		"episode_id": episode.ID,
		"title":      episode.Title,
		"removed":    result.Removed,
		"review":     result.Review,
		"transcript": transcript,
	}, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(filepath.Join(dir, filepath.Base(episode.ID)+".json"), data, 0o644)
}
