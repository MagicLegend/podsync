package update

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/mxpv/podsync/pkg/adremoval"
	"github.com/mxpv/podsync/pkg/feed"
	"github.com/mxpv/podsync/pkg/model"
)

// AdRemover processes downloaded files before they are published
type AdRemover interface {
	Process(ctx context.Context, feedConfig *feed.Config, episode *model.Episode, input, workDir string) (*adremoval.Result, error)
	Duration(ctx context.Context, path string) (float64, error)
}

// SetAdRemover installs the processor used by feeds with ad removal enabled
func (u *Manager) SetAdRemover(remover AdRemover) {
	u.adRemover = remover
}

func (u *Manager) adRemovalEnabled(feedConfig *feed.Config) bool {
	return u.adRemover != nil && feedConfig.AdRemoval.IsEnabled() && feedConfig.Format != model.FormatVideo
}

type processedEpisode struct {
	file    *os.File
	workDir string
}

func (p *processedEpisode) cleanup() {
	if err := os.RemoveAll(p.workDir); err != nil {
		log.WithError(err).Error("could not remove work dir")
	}
}

// removeAds turns a downloaded file into the file to publish and records it as pending in the database.
// The episode stays unpublished until the caller stored the file and applied the pending record.
func (u *Manager) removeAds(ctx context.Context, feedConfig *feed.Config, episode *model.Episode, download io.Reader) (_ *processedEpisode, err error) {
	workDir, input, err := stageFile(feedConfig, episode, download)
	if err != nil {
		return nil, err
	}

	processed := &processedEpisode{workDir: workDir}
	defer func() {
		if err != nil {
			processed.cleanup()
		}
	}()

	var (
		attempts = 0
		status   = model.AdRemovalProcessed
	)
	if episode.AdRemoval != nil && episode.AdRemoval.Status == "" {
		attempts = episode.AdRemoval.Attempts
	}

	result, processErr := u.adRemover.Process(ctx, feedConfig, episode, input, workDir)
	if processErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		attempts++
		unsupported := errors.Is(processErr, adremoval.ErrUnsupported)
		publishOriginal := unsupported || (attempts >= feedConfig.AdRemoval.MaxAttempts &&
			feedConfig.AdRemoval.OnFailure == feed.OnFailurePublishOriginal)

		if !publishOriginal {
			if err := u.db.UpdateEpisode(feedConfig.ID, episode.ID, func(episode *model.Episode) error {
				episode.Status = model.EpisodeError
				episode.AdRemoval = &model.AdRemovalState{Attempts: attempts, LastError: processErr.Error()}
				return nil
			}); err != nil {
				return nil, err
			}
			return nil, errors.Wrapf(processErr, "attempt %d of %d", attempts, feedConfig.AdRemoval.MaxAttempts)
		}

		log.WithError(processErr).Errorf("publishing episode %q with advertisements", episode.ID)
		status = model.AdRemovalOriginal
		duration, err := u.adRemover.Duration(ctx, input)
		if err != nil {
			duration = float64(episode.Duration)
		}
		result = &adremoval.Result{Path: input, Duration: duration, OriginalDuration: duration}
	}

	stat, err := os.Stat(result.Path)
	if err != nil {
		return nil, errors.Wrap(err, "failed to stat processed file")
	}

	state := newState(status, result, stat.Size())
	state.Attempts = attempts
	if processErr != nil {
		state.LastError = processErr.Error()
	}
	if err := u.db.UpdateEpisode(feedConfig.ID, episode.ID, func(episode *model.Episode) error {
		episode.AdRemoval = state
		return nil
	}); err != nil {
		return nil, err
	}

	processed.file, err = os.Open(result.Path)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open processed file")
	}

	return processed, nil
}

func newState(status model.AdRemovalStatus, result *adremoval.Result, size int64) *model.AdRemovalState {
	return &model.AdRemovalState{
		Status:           status,
		ProcessedAt:      time.Now().UTC(),
		OriginalDuration: result.OriginalDuration,
		Removed:          result.Removed,
		Review:           result.Review,
		Pending: &model.PendingPublish{
			Size:     size,
			Duration: int64(math.Round(result.Duration)),
		},
	}
}

// stageFile copies a file into a new work directory, keeping the published extension
func stageFile(feedConfig *feed.Config, episode *model.Episode, source io.Reader) (string, string, error) {
	workDir, err := os.MkdirTemp("", "podsync-adremoval-")
	if err != nil {
		return "", "", errors.Wrap(err, "failed to create work dir")
	}

	path := filepath.Join(workDir, "input"+filepath.Ext(feed.EpisodeName(feedConfig, episode)))
	file, err := os.Create(path)
	if err == nil {
		_, err = io.Copy(file, source)
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		os.RemoveAll(workDir)
		return "", "", errors.Wrap(err, "failed to stage downloaded file")
	}

	return workDir, path, nil
}

func isPending(episode *model.Episode, size int64) bool {
	return episode.AdRemoval != nil && episode.AdRemoval.Pending != nil && episode.AdRemoval.Pending.Size == size
}

// applyPending records the actual size and duration of the stored file
func applyPending(episode *model.Episode) error {
	if episode.AdRemoval == nil || episode.AdRemoval.Pending == nil {
		return errors.New("episode has no pending file")
	}
	episode.Size = episode.AdRemoval.Pending.Size
	episode.Duration = episode.AdRemoval.Pending.Duration
	episode.Status = model.EpisodeDownloaded
	episode.AdRemoval.Pending = nil
	return nil
}

func adRemovalGivenUp(feedConfig *feed.Config, episode *model.Episode) bool {
	cfg := feedConfig.AdRemoval
	return cfg.IsEnabled() && cfg.OnFailure == feed.OnFailureSkip && episode.Status == model.EpisodeError &&
		episode.AdRemoval != nil && episode.AdRemoval.Attempts >= cfg.MaxAttempts
}

// recoverPublishing fixes database records of published episodes whose replacement was interrupted
func (u *Manager) recoverPublishing(ctx context.Context, feedConfig *feed.Config) error {
	var interrupted []*model.Episode
	if err := u.db.WalkEpisodes(ctx, feedConfig.ID, func(episode *model.Episode) error {
		if episode.Status == model.EpisodeDownloaded && episode.AdRemoval != nil && episode.AdRemoval.Pending != nil {
			interrupted = append(interrupted, episode)
		}
		return nil
	}); err != nil {
		return err
	}

	for _, episode := range interrupted {
		size, err := u.fs.Size(ctx, fmt.Sprintf("%s/%s", feedConfig.ID, feed.EpisodeName(feedConfig, episode)))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		replaced := err == nil && isPending(episode, size)

		log.WithFields(log.Fields{"episode_id": episode.ID, "replaced": replaced}).Warn("recovering interrupted processing")
		if err := u.db.UpdateEpisode(feedConfig.ID, episode.ID, func(episode *model.Episode) error {
			if replaced {
				return applyPending(episode)
			}
			// The old file is still published. Removed ranges are kept, so that the next reprocessing
			// downloads the original audio instead of trusting the published file.
			episode.AdRemoval.Status = ""
			episode.AdRemoval.Pending = nil
			return nil
		}); err != nil {
			return err
		}
	}

	return nil
}
