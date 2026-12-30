package adremoval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"time"

	"github.com/pkg/errors"
)

const sponsorBlockURL = "https://sponsor.ajay.app"

type sponsorBlock struct {
	baseURL string
	client  *http.Client
}

func newSponsorBlock() *sponsorBlock {
	return &sponsorBlock{baseURL: sponsorBlockURL, client: &http.Client{Timeout: 15 * time.Second}}
}

// segments returns "sponsor" segments of a YouTube video. Only a hash prefix of the ID leaves the machine.
func (s *sponsorBlock) segments(ctx context.Context, videoID string, duration float64) ([]interval, error) {
	hash := sha256.Sum256([]byte(videoID))
	address := s.baseURL + "/api/skipSegments/" + hex.EncodeToString(hash[:])[:4] +
		"?categories=" + url.QueryEscape(`["sponsor"]`)

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}

	response, err := s.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, errors.Errorf("SponsorBlock responded with %s", response.Status)
	}

	var videos []struct {
		VideoID  string `json:"videoID"`
		Segments []struct {
			Segment       []float64 `json:"segment"`
			ActionType    string    `json:"actionType"`
			VideoDuration float64   `json:"videoDuration"`
		} `json:"segments"`
	}
	if err := json.NewDecoder(response.Body).Decode(&videos); err != nil {
		return nil, errors.Wrap(err, "failed to decode SponsorBlock response")
	}

	var result []interval
	for _, video := range videos {
		if video.VideoID != videoID {
			continue
		}
		for _, item := range video.Segments {
			if len(item.Segment) != 2 || (item.ActionType != "" && item.ActionType != "skip") {
				continue
			}
			// Timestamps are useless if the video was edited since the segment was submitted
			if item.VideoDuration > 0 && math.Abs(item.VideoDuration-duration) > 3 {
				continue
			}
			result = append(result, interval{start: item.Segment[0], end: item.Segment[1]})
		}
	}
	return result, nil
}
