package adremoval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mxpv/podsync/pkg/feed"
	"github.com/mxpv/podsync/pkg/model"
)

func requireFFmpeg(t *testing.T) {
	for _, binary := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s is not installed", binary)
		}
	}
}

func ffmpeg(t *testing.T, args ...string) string {
	output, err := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...).Output()
	require.NoError(t, err)
	return string(output)
}

// sample creates 60 seconds of AAC audio with tags, chapters and cover art
func sample(t *testing.T) string {
	requireFFmpeg(t)

	var (
		dir      = t.TempDir()
		path     = filepath.Join(dir, "episode.m4a")
		metadata = filepath.Join(dir, "meta.txt")
		cover    = filepath.Join(dir, "cover.png")
	)
	require.NoError(t, os.WriteFile(metadata, []byte(";FFMETADATA1\ntitle=Episode 1\nartist=Artist\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=30000\ntitle=Intro\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=30000\nEND=60000\ntitle=Nieuws\n"), 0o600))
	ffmpeg(t, "-f", "lavfi", "-i", "color=c=red:s=32x32", "-frames:v", "1", cover)
	ffmpeg(t, "-f", "lavfi", "-i", "anoisesrc=r=44100:d=60:a=0.3", "-i", metadata, "-i", cover,
		"-map", "0:a", "-map", "2:v", "-map_metadata", "1", "-c:a", "aac", "-c:v", "copy",
		"-disposition:v", "attached_pic", path)
	return path
}

func packetHashes(t *testing.T, path string) []string {
	var hashes []string
	for _, line := range strings.Split(ffmpeg(t, "-i", path, "-map", "0:a", "-c", "copy", "-f", "framemd5", "-"), "\n") {
		if fields := strings.Split(line, ","); len(fields) == 6 && !strings.HasPrefix(line, "#") {
			hashes = append(hashes, strings.TrimSpace(fields[5]))
		}
	}
	return hashes
}

func TestCutCopiesAudioAndPreservesMetadata(t *testing.T) {
	var (
		ctx    = context.Background()
		input  = sample(t)
		output = filepath.Join(t.TempDir(), "clean.m4a")
	)

	info, err := probe(ctx, input)
	require.NoError(t, err)

	removed := []model.AdSegment{{Start: 0, End: 5}, {Start: 20, End: 30}, {Start: 50, End: info.duration}}
	require.NoError(t, cut(ctx, input, output, info, removed))

	cleaned, err := probe(ctx, output)
	require.NoError(t, err)
	assert.InDelta(t, 35, cleaned.duration, 0.3)
	assert.Equal(t, "aac", cleaned.codec)
	assert.True(t, cleaned.hasCover)
	require.Len(t, cleaned.chapters, 2)
	assert.Equal(t, "Nieuws", cleaned.chapters[1].Tags["title"])
	assert.Equal(t, "15.000000", cleaned.chapters[1].StartTime)

	tags, err := runCommand(ctx, "ffprobe", "-v", "error", "-show_entries", "format_tags", "-of", "default", output)
	require.NoError(t, err)
	assert.Contains(t, string(tags), "title=Episode 1")
	assert.Contains(t, string(tags), "artist=Artist")

	// Every packet of the result is a packet of the source: nothing was re-encoded
	original := map[string]bool{}
	for _, hash := range packetHashes(t, input) {
		original[hash] = true
	}
	hashes := packetHashes(t, output)
	require.NotEmpty(t, hashes)
	for _, hash := range hashes {
		require.True(t, original[hash])
	}
}

type fakeInference struct {
	segments    []Segment
	probability float64
}

func (f fakeInference) Transcribe(context.Context, *feed.AdRemoval, string) (*Transcript, error) {
	return &Transcript{Segments: f.segments}, nil
}

func (f fakeInference) Classify(_ context.Context, _ *feed.AdRemoval, _ string, prompts []string) ([]float64, error) {
	result := make([]float64, len(prompts))
	for i, prompt := range prompts {
		if strings.Contains(prompt, "promo code") {
			result[i] = f.probability
		}
	}
	return result, nil
}

func testFeed(t *testing.T) *feed.Config {
	enabled, sponsorBlock := true, false
	return &feed.Config{ID: "test", AdRemoval: feed.ResolveAdRemoval(nil,
		&feed.AdRemoval{Enabled: &enabled, SponsorBlock: &sponsorBlock}, t.TempDir())}
}

func TestProcess(t *testing.T) {
	var (
		input     = sample(t)
		episode   = &model.Episode{ID: "abc", VideoURL: "https://youtube.com/watch?v=abc"}
		inference = fakeInference{probability: 0.99, segments: []Segment{
			speech(1, 14, "nl", "Welkom."),
			speech(20, 40, "en", "Use promo code PODCAST."),
			speech(45, 59, "nl", "Tot ziens."),
		}}
	)

	cfg := testFeed(t)
	result, err := New(inference).Process(context.Background(), cfg, episode, input, t.TempDir())
	require.NoError(t, err)
	assert.NotEqual(t, input, result.Path)
	assert.InDelta(t, 60, result.OriginalDuration, 0.2)
	assert.InDelta(t, 38, result.Duration, 0.3)
	assert.Len(t, result.Removed, 1)
	assert.FileExists(t, filepath.Join(cfg.AdRemoval.CacheDir, "reports", "test", "abc.json"))

	inference.probability = 0.2
	result, err = New(inference).Process(context.Background(), cfg, episode, input, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, input, result.Path, "the original file is published if nothing is removed")
	assert.Empty(t, result.Removed)
}

func TestProcessRejectsVideo(t *testing.T) {
	requireFFmpeg(t)
	path := filepath.Join(t.TempDir(), "video.mp4")
	ffmpeg(t, "-f", "lavfi", "-i", "color=s=32x32:d=1", "-f", "lavfi", "-i", "sine=d=1", "-c:a", "aac", path)

	_, err := New(fakeInference{}).Process(context.Background(), testFeed(t), &model.Episode{ID: "a"}, path, t.TempDir())
	assert.ErrorIs(t, err, ErrUnsupported)
}

func TestSponsorBlockSegments(t *testing.T) {
	hash := sha256.Sum256([]byte("abc"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/skipSegments/"+hex.EncodeToString(hash[:])[:4] {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"videoID":"other","segments":[{"segment":[1,2]}]},{"videoID":"abc","segments":[
			{"segment":[10,20],"actionType":"skip","videoDuration":100},
			{"segment":[30,40],"actionType":"mute"},
			{"segment":[50,60],"videoDuration":300}]}]`)
	}))
	defer server.Close()

	client := &sponsorBlock{baseURL: server.URL, client: server.Client()}
	segments, err := client.segments(context.Background(), "abc", 100)
	require.NoError(t, err)
	assert.Equal(t, []interval{{start: 10, end: 20}}, segments)

	segments, err = client.segments(context.Background(), "unknown", 100)
	require.NoError(t, err)
	assert.Empty(t, segments)
}
