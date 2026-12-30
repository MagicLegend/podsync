package feed

import (
	"github.com/pkg/errors"
)

const (
	DefaultWhisperModel        = "base"
	DefaultClassifierModel     = "jncraton/Qwen2.5-1.5B-Instruct-ct2-int8@55bb006d27f0b32c8b872a49fecc1d27b5071276"
	DefaultConfidenceThreshold = 0.9
	DefaultAdRemovalAttempts   = 3
	DefaultAdRemovalTimeout    = 240 // minutes

	OnFailurePublishOriginal = "publish_original"
	OnFailureSkip            = "skip"
)

// AdRemoval configures local advertisement detection and removal.
// Zero values mean "inherit from the global section, then use the default".
type AdRemoval struct {
	// Enabled turns advertisement removal on (off by default)
	Enabled *bool `toml:"enabled"`
	// WhisperModel is a faster-whisper model name, Hugging Face repository or local path
	WhisperModel string `toml:"whisper_model"`
	// ClassifierModel is a CTranslate2 ChatML model, as "repo", "repo@revision" or local path
	ClassifierModel string `toml:"classifier_model"`
	// Device is "auto", "cpu" or "cuda"
	Device string `toml:"device"`
	// ComputeType is "auto" or a CTranslate2 compute type such as "int8"
	ComputeType string `toml:"compute_type"`
	// ConfidenceThreshold is the minimum classifier confidence required to remove a segment
	ConfidenceThreshold float64 `toml:"confidence_threshold"`
	// SponsorBlock uses SponsorBlock "sponsor" segments for YouTube episodes
	SponsorBlock *bool `toml:"sponsorblock"`
	// CacheDir keeps model weights and analysis reports
	CacheDir string `toml:"cache_dir"`
	// MaxAttempts is the number of processing attempts before OnFailure applies
	MaxAttempts int `toml:"max_attempts"`
	// OnFailure is "publish_original" or "skip"
	OnFailure string `toml:"on_failure"`
	// Timeout in minutes for processing a single episode
	Timeout int `toml:"timeout"`
	// CommercialPhrases are extra case insensitive phrases (e.g. brand names) that count as commercial evidence
	CommercialPhrases []string `toml:"commercial_phrases"`
}

func (a *AdRemoval) IsEnabled() bool {
	return a != nil && a.Enabled != nil && *a.Enabled
}

func (a *AdRemoval) UseSponsorBlock() bool {
	return a != nil && (a.SponsorBlock == nil || *a.SponsorBlock)
}

func (a *AdRemoval) Validate() error {
	if a == nil {
		return nil
	}

	switch a.Device {
	case "", "auto", "cpu", "cuda":
	default:
		return errors.Errorf("unknown device %q", a.Device)
	}

	switch a.OnFailure {
	case "", OnFailurePublishOriginal, OnFailureSkip:
	default:
		return errors.Errorf("unknown on_failure %q", a.OnFailure)
	}

	// Values at or below 0.5 would remove segments the classifier considers content
	if a.ConfidenceThreshold != 0 && (a.ConfidenceThreshold <= 0.5 || a.ConfidenceThreshold > 1) {
		return errors.New("confidence_threshold must be greater than 0.5 and at most 1")
	}

	if a.MaxAttempts < 0 || a.Timeout < 0 {
		return errors.New("max_attempts and timeout can't be negative")
	}

	return nil
}

// ResolveAdRemoval merges per-feed settings over global settings and applies defaults
func ResolveAdRemoval(global, local *AdRemoval, defaultCacheDir string) *AdRemoval {
	result := AdRemoval{
		WhisperModel:        DefaultWhisperModel,
		ClassifierModel:     DefaultClassifierModel,
		Device:              "auto",
		ComputeType:         "auto",
		ConfidenceThreshold: DefaultConfidenceThreshold,
		CacheDir:            defaultCacheDir,
		MaxAttempts:         DefaultAdRemovalAttempts,
		OnFailure:           OnFailurePublishOriginal,
		Timeout:             DefaultAdRemovalTimeout,
	}

	for _, override := range []*AdRemoval{global, local} {
		if override != nil {
			result.merge(override)
		}
	}

	return &result
}

func (a *AdRemoval) merge(o *AdRemoval) {
	if o.Enabled != nil {
		a.Enabled = o.Enabled
	}
	if o.SponsorBlock != nil {
		a.SponsorBlock = o.SponsorBlock
	}
	setString(&a.WhisperModel, o.WhisperModel)
	setString(&a.ClassifierModel, o.ClassifierModel)
	setString(&a.Device, o.Device)
	setString(&a.ComputeType, o.ComputeType)
	setString(&a.CacheDir, o.CacheDir)
	setString(&a.OnFailure, o.OnFailure)
	if len(o.CommercialPhrases) > 0 {
		a.CommercialPhrases = o.CommercialPhrases
	}
	if o.ConfidenceThreshold != 0 {
		a.ConfidenceThreshold = o.ConfidenceThreshold
	}
	if o.MaxAttempts != 0 {
		a.MaxAttempts = o.MaxAttempts
	}
	if o.Timeout != 0 {
		a.Timeout = o.Timeout
	}
}

func setString(dst *string, value string) {
	if value != "" {
		*dst = value
	}
}
