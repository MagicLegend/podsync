package update

import (
	"context"
	"fmt"
	"os"
	"sort"

	"github.com/hashicorp/go-multierror"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/mxpv/podsync/pkg/feed"
	"github.com/mxpv/podsync/pkg/model"
	"github.com/mxpv/podsync/pkg/ytdl"
)

// ReprocessOptions selects the downloaded episodes to run advertisement removal on
type ReprocessOptions struct {
	// EpisodeID limits reprocessing to a single episode
	EpisodeID string
	// Force includes episodes that were already processed
	Force bool
}

// Reprocess runs advertisement removal on published episodes, then rebuilds the XML and OPML files.
// Episodes keep their ID, title and publication date. A failure leaves the published episode untouched.
func (u *Manager) Reprocess(ctx context.Context, feedConfig *feed.Config, options ReprocessOptions) (int, error) {
	if !u.adRemovalEnabled(feedConfig) {
		return 0, errors.Errorf("ad removal is not enabled for audio feed %q", feedConfig.ID)
	}

	if err := u.recoverPublishing(ctx, feedConfig); err != nil {
		return 0, errors.Wrap(err, "recovery failed")
	}

	var list []*model.Episode
	if err := u.db.WalkEpisodes(ctx, feedConfig.ID, func(episode *model.Episode) error {
		done := episode.AdRemoval != nil && episode.AdRemoval.Status == model.AdRemovalProcessed
		if episode.Status == model.EpisodeDownloaded && (options.Force || !done) &&
			(options.EpisodeID == "" || options.EpisodeID == episode.ID) {
			list = append(list, episode)
		}
		return nil
	}); err != nil {
		return 0, err
	}

	sort.Slice(list, func(i, j int) bool { return list[i].PubDate.After(list[j].PubDate) })
	log.WithField("feed_id", feedConfig.ID).Infof("reprocessing %d episode(s)", len(list))

	var (
		result *multierror.Error
		count  int
	)
	for _, episode := range list {
		if ctx.Err() != nil {
			result = multierror.Append(result, ctx.Err())
			break
		}
		if err := u.reprocessEpisode(ctx, feedConfig, episode); err != nil {
			log.WithError(err).Errorf("failed to reprocess episode %q", episode.ID)
			result = multierror.Append(result, errors.Wrapf(err, "episode %s", episode.ID))
			// Stop sending requests, the remaining episodes can be reprocessed later
			if errors.Is(err, ytdl.ErrTooManyRequests) {
				break
			}
			continue
		}
		count++
	}

	if err := u.buildXML(ctx, feedConfig); err != nil {
		return count, errors.Wrap(err, "xml build failed")
	}
	if err := u.buildOPML(ctx); err != nil {
		return count, errors.Wrap(err, "opml build failed")
	}

	return count, result.ErrorOrNil()
}

func (u *Manager) reprocessEpisode(ctx context.Context, feedConfig *feed.Config, episode *model.Episode) error {
	var (
		path       = fmt.Sprintf("%s/%s", feedConfig.ID, feed.EpisodeName(feedConfig, episode))
		workDir    string
		input      string
		downloaded bool
	)

	// The stored file is the best source, unless audio was already removed from it
	if episode.AdRemoval == nil || len(episode.AdRemoval.Removed) == 0 {
		if file, err := u.fs.Open("/" + path); err == nil {
			workDir, input, err = stageFile(feedConfig, episode, file)
			file.Close()
			if err != nil {
				return err
			}
		}
	}

	if input == "" {
		source, err := u.downloader.Download(ctx, feedConfig, episode)
		if err != nil {
			return errors.Wrap(err, "failed to download original audio")
		}
		workDir, input, err = stageFile(feedConfig, episode, source)
		source.Close()
		if err != nil {
			return err
		}
		downloaded = true
	}

	defer os.RemoveAll(workDir)

	result, err := u.adRemover.Process(ctx, feedConfig, episode, input, workDir)
	if err != nil {
		return err
	}

	replace := downloaded || result.Path != input

	file, err := os.Open(result.Path)
	if err != nil {
		return errors.Wrap(err, "failed to open processed file")
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return err
	}

	state := newState(model.AdRemovalProcessed, result, stat.Size())
	if err := u.db.UpdateEpisode(feedConfig.ID, episode.ID, func(episode *model.Episode) error {
		episode.AdRemoval = state
		return nil
	}); err != nil {
		return err
	}

	if replace {
		if _, err := u.fs.Create(ctx, path, file); err != nil {
			return errors.Wrap(err, "failed to replace published file")
		}
	}

	return u.db.UpdateEpisode(feedConfig.ID, episode.ID, applyPending)
}
