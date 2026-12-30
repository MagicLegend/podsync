package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEpisodeRecordsStayCompatible(t *testing.T) {
	// A record written before ad removal existed
	record := `{"id":"a","title":"T","description":"","thumbnail":"","duration":10,"video_url":"u",` +
		`"pub_date":"2026-01-02T03:04:05Z","size":5,"order":"0","status":"downloaded"}`

	var episode Episode
	require.NoError(t, json.Unmarshal([]byte(record), &episode))
	assert.Nil(t, episode.AdRemoval)

	data, err := json.Marshal(episode)
	require.NoError(t, err)
	assert.JSONEq(t, record, string(data))
}
