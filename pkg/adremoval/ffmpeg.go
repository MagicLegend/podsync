package adremoval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/pkg/errors"

	"github.com/mxpv/podsync/pkg/model"
)

type chapter struct {
	StartTime string            `json:"start_time"`
	EndTime   string            `json:"end_time"`
	Tags      map[string]string `json:"tags"`
}

type mediaInfo struct {
	duration float64
	codec    string
	hasVideo bool
	hasCover bool
	chapters []chapter
}

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, errors.Wrapf(err, "%s failed: %s", name, tail(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func tail(output string) string {
	const limit = 2000
	output = strings.TrimSpace(output)
	if len(output) > limit {
		return output[len(output)-limit:]
	}
	return output
}

func probe(ctx context.Context, path string) (*mediaInfo, error) {
	output, err := runCommand(ctx, "ffprobe", "-v", "error", "-print_format", "json",
		"-show_format", "-show_streams", "-show_chapters", path)
	if err != nil {
		return nil, err
	}

	var data struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecName   string         `json:"codec_name"`
			CodecType   string         `json:"codec_type"`
			Disposition map[string]int `json:"disposition"`
		} `json:"streams"`
		Chapters []chapter `json:"chapters"`
	}
	if err := json.Unmarshal(output, &data); err != nil {
		return nil, errors.Wrap(err, "failed to parse ffprobe output")
	}

	info := &mediaInfo{chapters: data.Chapters}
	info.duration, err = strconv.ParseFloat(data.Format.Duration, 64)
	if err != nil || info.duration <= 0 {
		return nil, errors.Errorf("ffprobe reported no duration for %q", path)
	}

	for _, stream := range data.Streams {
		switch {
		case stream.CodecType == "audio" && info.codec == "":
			info.codec = stream.CodecName
		case stream.CodecType == "video" && stream.Disposition["attached_pic"] == 1:
			info.hasCover = true
		case stream.CodecType == "video":
			info.hasVideo = true
		}
	}

	if info.codec == "" {
		return nil, errors.Errorf("no audio stream in %q", path)
	}

	return info, nil
}

// keptRanges returns the complement of the removed (sorted, non overlapping) ranges
func keptRanges(removed []model.AdSegment, duration float64) []interval {
	var (
		result []interval
		cursor = 0.0
	)
	for _, r := range removed {
		if r.Start-cursor > 0.05 {
			result = append(result, interval{start: cursor, end: r.Start})
		}
		cursor = math.Max(cursor, r.End)
	}
	if duration-cursor > 0.05 {
		result = append(result, interval{start: cursor, end: duration})
	}
	return result
}

var metadataEscaper = strings.NewReplacer(`\`, `\\`, "=", `\=`, ";", `\;`, "#", `\#`, "\n", "\\\n")

// shiftedChapters moves chapter marks to their position in the cut audio, as an ffmetadata document
func shiftedChapters(chapters []chapter, kept []interval) (string, int) {
	position := func(t float64) float64 {
		total := 0.0
		for _, k := range kept {
			total += math.Max(0, math.Min(t, k.end)-k.start)
		}
		return total
	}

	var (
		document = strings.Builder{}
		count    = 0
	)
	document.WriteString(";FFMETADATA1\n")
	for _, c := range chapters {
		start, err1 := strconv.ParseFloat(c.StartTime, 64)
		end, err2 := strconv.ParseFloat(c.EndTime, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		start, end = position(start), position(end)
		if end-start < 1 {
			continue
		}
		fmt.Fprintf(&document, "[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\n", int64(start*1000), int64(end*1000))
		if title := c.Tags["title"]; title != "" {
			fmt.Fprintf(&document, "title=%s\n", metadataEscaper.Replace(title))
		}
		count++
	}
	return document.String(), count
}

// cut removes the given ranges from an audio file without re-encoding
func cut(ctx context.Context, input, output string, info *mediaInfo, removed []model.AdSegment) error {
	kept := keptRanges(removed, info.duration)
	if len(kept) == 0 {
		return errors.New("nothing would be left after cutting")
	}

	absolute, err := filepath.Abs(input)
	if err != nil {
		return err
	}
	quoted := strings.ReplaceAll(absolute, "'", `'\''`)

	list := strings.Builder{}
	list.WriteString("ffconcat version 1.0\n")
	for _, k := range kept {
		fmt.Fprintf(&list, "file '%s'\ninpoint %.3f\noutpoint %.3f\n", quoted, k.start, k.end)
	}

	listPath := output + ".ffconcat"
	if err := os.WriteFile(listPath, []byte(list.String()), 0o600); err != nil {
		return errors.Wrap(err, "failed to write concat list")
	}
	defer os.Remove(listPath)

	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "concat", "-safe", "0", "-i", listPath,
		"-i", input,
	}

	chapterInput := "-1"
	if document, count := shiftedChapters(info.chapters, kept); count > 0 {
		chaptersPath := output + ".ffmetadata"
		if err := os.WriteFile(chaptersPath, []byte(document), 0o600); err != nil {
			return errors.Wrap(err, "failed to write chapters")
		}
		defer os.Remove(chaptersPath)
		args = append(args, "-f", "ffmetadata", "-i", chaptersPath)
		chapterInput = "2"
	}

	args = append(args, "-map", "0:a:0", "-map_metadata", "1", "-map_metadata:s:a:0", "1:s:a:0", "-map_chapters", chapterInput)

	switch strings.ToLower(filepath.Ext(output)) {
	case ".m4a", ".mp4", ".m4b":
		if info.hasCover {
			args = append(args, "-map", "1:v:0", "-disposition:v:0", "attached_pic")
		}
		args = append(args, "-movflags", "+faststart")
	case ".mp3":
		if info.hasCover {
			args = append(args, "-map", "1:v:0", "-disposition:v:0", "attached_pic")
		}
	}

	args = append(args, "-c", "copy", output)

	if _, err := runCommand(ctx, "ffmpeg", args...); err != nil {
		return err
	}
	return nil
}
