package update

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mxpv/podsync/pkg/adremoval"
	"github.com/mxpv/podsync/pkg/db"
	"github.com/mxpv/podsync/pkg/feed"
	"github.com/mxpv/podsync/pkg/fs"
	"github.com/mxpv/podsync/pkg/model"
	"github.com/mxpv/podsync/pkg/ytdl"
)

const original = "intro-ADVERTISEMENT-outro"

type fakeDownloader struct{ calls int }

func (f *fakeDownloader) Download(context.Context, *feed.Config, *model.Episode) (io.ReadCloser, error) {
	f.calls++
	return io.NopCloser(strings.NewReader(original)), nil
}

func (f *fakeDownloader) PlaylistMetadata(context.Context, string) (ytdl.PlaylistMetadata, error) {
	return ytdl.PlaylistMetadata{}, nil
}

type fakeRemover struct {
	err   error
	calls int
}

func (f *fakeRemover) Process(_ context.Context, _ *feed.Config, _ *model.Episode, input, workDir string) (*adremoval.Result, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	data, err := os.ReadFile(input)
	if err != nil {
		return nil, err
	}
	cleaned := strings.ReplaceAll(string(data), "-ADVERTISEMENT", "")
	if cleaned == string(data) {
		return &adremoval.Result{Path: input, Duration: 70.4, OriginalDuration: 70.4}, nil
	}
	output := filepath.Join(workDir, "clean.m4a")
	return &adremoval.Result{
		Path: output, Duration: 70.4, OriginalDuration: 100,
		Removed: []model.AdSegment{{Start: 10, End: 39.6}},
	}, os.WriteFile(output, []byte(cleaned), 0o600)
}

func (f *fakeRemover) Duration(context.Context, string) (float64, error) {
	return 100, nil
}

type fixture struct {
	manager    *Manager
	feed       *feed.Config
	db         *db.Badger
	dir        string
	downloader *fakeDownloader
	remover    *fakeRemover
}

var published = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func newFixture(t *testing.T) *fixture {
	database, err := db.NewBadger(&db.Config{Dir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })

	enabled := true
	config := &feed.Config{
		ID: "nl", PageSize: 10, Format: model.FormatCustom,
		CustomFormat: feed.CustomFormat{Extension: "m4a"},
		AdRemoval:    feed.ResolveAdRemoval(nil, &feed.AdRemoval{Enabled: &enabled, MaxAttempts: 2}, t.TempDir()),
	}
	require.NoError(t, database.AddFeed(context.Background(), "nl", &model.Feed{
		ID: "nl", Format: model.FormatCustom, Title: "Show",
		Episodes: []*model.Episode{{
			ID: "ep1", Title: "Aflevering", Duration: 100, Size: 999, PubDate: published, Status: model.EpisodeNew,
		}},
	}))

	var (
		dir        = t.TempDir()
		downloader = &fakeDownloader{}
		remover    = &fakeRemover{}
	)
	storage, err := fs.NewLocal(dir, false, false)
	require.NoError(t, err)
	manager, err := NewUpdater(map[string]*feed.Config{"nl": config}, nil, "http://host", downloader, database, storage)
	require.NoError(t, err)
	manager.SetAdRemover(remover)

	return &fixture{manager: manager, feed: config, db: database, dir: dir, downloader: downloader, remover: remover}
}

// run performs the part of Update that follows the platform API query
func (f *fixture) run(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, f.manager.recoverPublishing(ctx, f.feed))
	list, err := f.manager.fetchEpisodes(ctx, f.feed)
	require.NoError(t, err)
	require.NoError(t, f.manager.downloadEpisodes(ctx, f.feed, list))
	require.NoError(t, f.manager.buildXML(ctx, f.feed))
}

func (f *fixture) episode(t *testing.T) *model.Episode {
	episode, err := f.db.GetEpisode(context.Background(), "nl", "ep1")
	require.NoError(t, err)
	return episode
}

func (f *fixture) read(t *testing.T, name string) string {
	data, err := os.ReadFile(filepath.Join(f.dir, name))
	require.NoError(t, err)
	return string(data)
}

func TestPublishesProcessedFileWithActualMetadata(t *testing.T) {
	f := newFixture(t)
	f.run(t)
	f.run(t)

	episode := f.episode(t)
	assert.Equal(t, model.EpisodeDownloaded, episode.Status)
	assert.Equal(t, "Aflevering", episode.Title)
	assert.True(t, published.Equal(episode.PubDate))
	assert.EqualValues(t, len("intro-outro"), episode.Size)
	assert.EqualValues(t, 70, episode.Duration)
	assert.Equal(t, model.AdRemovalProcessed, episode.AdRemoval.Status)
	assert.Nil(t, episode.AdRemoval.Pending)
	assert.Equal(t, "intro-outro", f.read(t, "nl/ep1.m4a"))
	assert.Equal(t, 1, f.remover.calls, "episodes are processed once")

	xml := f.read(t, "nl.xml")
	assert.Contains(t, xml, `length="11"`)
	assert.Contains(t, xml, "<itunes:duration>1:10</itunes:duration>")
	assert.Contains(t, xml, "<guid>ep1</guid>")
}

func TestFailureIsRetriedThenPublishedUnmodified(t *testing.T) {
	f := newFixture(t)
	f.remover.err = errors.New("out of memory")

	f.run(t)
	assert.Equal(t, model.EpisodeError, f.episode(t).Status)
	assert.Equal(t, 1, f.episode(t).AdRemoval.Attempts)
	assert.NoFileExists(t, filepath.Join(f.dir, "nl/ep1.m4a"))
	assert.NotContains(t, f.read(t, "nl.xml"), "<guid>ep1</guid>")

	f.run(t)
	episode := f.episode(t)
	assert.Equal(t, model.EpisodeDownloaded, episode.Status)
	assert.Equal(t, model.AdRemovalOriginal, episode.AdRemoval.Status)
	assert.EqualValues(t, len(original), episode.Size)
	assert.Equal(t, original, f.read(t, "nl/ep1.m4a"))
}

func TestFailureCanSkipEpisode(t *testing.T) {
	f := newFixture(t)
	f.feed.AdRemoval.OnFailure = feed.OnFailureSkip
	f.remover.err = errors.New("broken")

	f.run(t)
	f.run(t)
	f.run(t)

	assert.Equal(t, 2, f.downloader.calls)
	assert.Equal(t, model.EpisodeError, f.episode(t).Status)
	assert.NoFileExists(t, filepath.Join(f.dir, "nl/ep1.m4a"))
}

func TestRecoversInterruptedPublishing(t *testing.T) {
	for name, stored := range map[string]string{"complete file": "intro-outro", "unknown file": "intr"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			require.NoError(t, f.db.UpdateEpisode("nl", "ep1", func(episode *model.Episode) error {
				episode.AdRemoval = &model.AdRemovalState{
					Status:  model.AdRemovalProcessed,
					Pending: &model.PendingPublish{Size: 11, Duration: 70},
				}
				return nil
			}))
			require.NoError(t, os.MkdirAll(filepath.Join(f.dir, "nl"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(f.dir, "nl/ep1.m4a"), []byte(stored), 0o600))

			f.run(t)

			assert.Equal(t, model.EpisodeDownloaded, f.episode(t).Status)
			assert.EqualValues(t, 70, f.episode(t).Duration)
			assert.Equal(t, "intro-outro", f.read(t, "nl/ep1.m4a"))
			if stored == "intro-outro" {
				assert.Zero(t, f.downloader.calls)
			} else {
				assert.Equal(t, 1, f.downloader.calls)
			}
		})
	}
}

func TestReprocessExistingEpisode(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// An episode downloaded by an earlier Podsync version
	require.NoError(t, f.db.UpdateEpisode("nl", "ep1", func(episode *model.Episode) error {
		episode.Status = model.EpisodeDownloaded
		episode.Size = int64(len(original))
		return nil
	}))
	require.NoError(t, os.MkdirAll(filepath.Join(f.dir, "nl"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(f.dir, "nl/ep1.m4a"), []byte(original), 0o600))

	// A failure leaves the published episode alone
	f.remover.err = errors.New("broken")
	_, err := f.manager.Reprocess(ctx, f.feed, ReprocessOptions{})
	assert.Error(t, err)
	assert.Equal(t, model.EpisodeDownloaded, f.episode(t).Status)
	assert.Equal(t, original, f.read(t, "nl/ep1.m4a"))

	f.remover.err = nil
	count, err := f.manager.Reprocess(ctx, f.feed, ReprocessOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	assert.Zero(t, f.downloader.calls, "the stored file is reused")
	assert.EqualValues(t, 11, f.episode(t).Size)
	assert.EqualValues(t, 70, f.episode(t).Duration)
	assert.True(t, published.Equal(f.episode(t).PubDate))
	assert.Contains(t, f.read(t, "nl.xml"), `length="11"`)

	count, err = f.manager.Reprocess(ctx, f.feed, ReprocessOptions{})
	require.NoError(t, err)
	assert.Zero(t, count)

	// The stored file was cut already, so forcing has to start from the original audio
	count, err = f.manager.Reprocess(ctx, f.feed, ReprocessOptions{Force: true, EpisodeID: "ep1"})
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	assert.Equal(t, 1, f.downloader.calls)
	assert.Equal(t, "intro-outro", f.read(t, "nl/ep1.m4a"))
}
