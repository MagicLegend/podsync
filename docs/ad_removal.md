# Local advertisement removal

Podsync can cut advertisements out of audio episodes before publishing them.
Everything runs locally: [faster-whisper](https://github.com/SYSTRAN/faster-whisper)
transcribes the episode, a small language model judges each passage, and FFmpeg
removes the confirmed ranges by stream copy, without re-encoding. Cover art,
tags and chapters are kept. No external AI service or YouTube account is used.

Detection is not perfect. Advertisements can be missed, and a few seconds of the
show next to an ad can be lost. Check the logs and reports for your own feeds.

## Configuration

Ad removal is off by default. `[ad_removal]` applies to all feeds,
`[feeds.ID.ad_removal]` overrides individual options of one feed.

```toml
[ad_removal]
enabled = true
whisper_model = "small"

[feeds.ID1]
url = "https://www.youtube.com/@CHANNEL_NAME"
format = "custom"
custom_format = { youtube_dl_format = "bestaudio[ext=m4a]", extension = "m4a" }

  [feeds.ID1.ad_removal]
  commercial_phrases = ["BRAND_NAME"]
```

| Option                 | Default            | Description                                                    |
|------------------------|--------------------|----------------------------------------------------------------|
| `enabled`              | `false`            | Turn ad removal on                                             |
| `whisper_model`        | `base`             | faster-whisper model name, Hugging Face repository or path     |
| `classifier_model`     | Qwen2.5 1.5B int8  | CTranslate2 ChatML model: `repo`, `repo@revision` or path      |
| `device`               | `auto`             | `auto`, `cpu` or `cuda`. `auto` falls back to CPU on GPU errors |
| `compute_type`         | `auto`             | CTranslate2 compute type such as `int8` or `int8_float32`      |
| `confidence_threshold` | `0.9`              | Above 0.5, at most 1. Higher removes less                      |
| `sponsorblock`         | `true`             | Also remove SponsorBlock "sponsor" segments (YouTube)          |
| `commercial_phrases`   | `[]`               | Extra phrases, e.g. brand names, that count as evidence        |
| `cache_dir`            | `{config dir}/models` | Model weights and analysis reports                          |
| `max_attempts`         | `3`                | Processing attempts before `on_failure` applies                |
| `on_failure`           | `publish_original` | `publish_original` or `skip` (never publish with ads)          |
| `timeout`              | `240`              | Minutes allowed for one episode                                |

Only audio feeds are processed (`format = "audio"` or an audio `custom`
format). `format = "audio"` makes yt-dlp re-encode to MP3, use the `custom`
M4A format above to keep the original AAC audio.

YouTube offers machine dubbed audio tracks for some videos. yt-dlp picks the
original language only when a JavaScript runtime (deno, included in the image)
is available.

With `sponsorblock` enabled, the first four characters of a hash of the video ID
are sent to `sponsor.ajay.app`. Models are downloaded from Hugging Face on first
use. The default classifier is Apache-2.0 licensed.

## How a passage is removed

* A passage must be classified as advertising with at least
  `confidence_threshold`.
* The same ad break must contain commercial wording (offers, prices, websites,
  calls to action, sponsor announcements, or your `commercial_phrases`). A
  different language alone is never a reason to remove something.
* Neighboring passages in the same language that are likely (but not certainly)
  advertising are removed with a confirmed break.
* If more than 60% of an episode looks like advertising, nothing is removed
  (SponsorBlock segments excepted).

Brand advertisements without any offer or call to action are therefore kept.
They are logged as `kept possible advertisement for review`; adding the brand to
`commercial_phrases` removes them.

`{cache_dir}/reports/{feed}/{episode}.json` holds the transcript and the removed
and doubtful ranges, with timestamps of the original audio. `confidence` of a
removed range is the highest score within it.

## Docker

```bash
docker compose -f docker-compose.adremoval.yml up -d --build
```

Instead of building locally, you can use the image published by the
[Ad removal image](../.github/workflows/adremoval.yml) workflow. It runs on
pushes to `main` (GitHub Actions must be enabled on a fork) or manually from the
Actions tab, and publishes `ghcr.io/{owner}/podsync-adremoval:latest`, for
example `ghcr.io/magiclegend/podsync-adremoval:latest`.

The image includes FFmpeg, yt-dlp, deno and the Python runtime. Persist these
paths:

| Path               | Content                                      |
|--------------------|----------------------------------------------|
| `/app/config.toml` | Configuration                                |
| `/app/db`          | Database                                     |
| `/app/data`        | Episodes (`storage.local.data_dir`)          |
| `/app/models`      | Model weights (about 1.6 GB with `base`) and reports |

For a CPU only image, build with `--build-arg GPU=false` and remove `runtime`
and `environment` from the Compose file.

### NVIDIA GPU and Unraid

Install the *Nvidia Driver* plugin and pick a driver that still supports your
card (Pascal cards such as the GTX 1060 are dropped by the newest branches).
The driver must support CUDA 12. With the Unraid Docker UI, build the image
first (`docker build -f Dockerfile.adremoval -t podsync-adremoval .`), then add
`--runtime=nvidia` to *Extra Parameters* and set `NVIDIA_VISIBLE_DEVICES=all`.

The log shows `loading whisper model ... on cuda` when the GPU is used.

## Processing existing episodes

Enabling ad removal affects new downloads only. To process episodes that were
already downloaded, stop Podsync first (it locks the database):

```bash
docker compose -f docker-compose.adremoval.yml stop podsync
docker compose -f docker-compose.adremoval.yml run --rm podsync --no-banner \
  --reprocess-ads --reprocess-feed ID1
docker compose -f docker-compose.adremoval.yml up -d
```

* `--reprocess-episode ID` limits this to one episode.
* `--reprocess-force` includes processed episodes, for example after changing
  settings. Episodes that had audio removed are downloaded again.

Episodes keep their GUID, title and publication date. Podcast apps that already
downloaded an episode usually keep their old copy.

## Migrating from the official image

1. Stop the container and back up the database directory and `config.toml`.
2. Pull or build the image (see above) and replace the image name in your container.
   Keep the same config, database and data volumes, and add `/app/models`.
3. Add `[ad_removal]` to the configuration and start the container. Without
   that section Podsync behaves as before.

Do not change the `format` or extension of a feed that has downloaded episodes:
their file names, and therefore their links, depend on it. A feed with
`format = "audio"` can keep it (MP3 files are processed too), or add a new feed
ID for M4A.

To go back, switch the image again. The database stays compatible: upstream
ignores the added fields. Files that had advertisements removed stay cut.

## Troubleshooting

* `ad removal dependencies are missing` at startup: outside the image, install
  `requirements-adremoval.txt` and FFmpeg, and set `PODSYNC_PYTHON` to that
  Python interpreter.
* Slow model downloads: set `HF_HUB_DISABLE_XET=1`.
* Long processing times: feeds are processed one after another. Use a smaller
  `page_size` for the first run.
