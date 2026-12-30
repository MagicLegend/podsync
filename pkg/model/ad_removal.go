package model

import "time"

type AdRemovalStatus string

const (
	// AdRemovalProcessed marks an episode that was analyzed, whether or not anything was removed
	AdRemovalProcessed = AdRemovalStatus("processed")
	// AdRemovalOriginal marks an episode published unmodified because it could not be processed
	AdRemovalOriginal = AdRemovalStatus("original")
)

// AdSegment is a time range (in seconds of the original audio) found by advertisement detection
type AdSegment struct {
	Start      float64 `json:"start"`
	End        float64 `json:"end"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
	Text       string  `json:"text,omitempty"`
}

// PendingPublish describes a processed file that is about to be written to storage
type PendingPublish struct {
	Size     int64 `json:"size"`
	Duration int64 `json:"duration"`
}

// AdRemovalState is the persisted advertisement removal state of an episode
type AdRemovalState struct {
	Status           AdRemovalStatus `json:"status,omitempty"`
	Attempts         int             `json:"attempts,omitempty"`
	LastError        string          `json:"last_error,omitempty"`
	ProcessedAt      time.Time       `json:"processed_at,omitempty"`
	OriginalDuration float64         `json:"original_duration,omitempty"`
	Removed          []AdSegment     `json:"removed,omitempty"`
	Review           []AdSegment     `json:"review,omitempty"`
	Pending          *PendingPublish `json:"pending,omitempty"`
}
