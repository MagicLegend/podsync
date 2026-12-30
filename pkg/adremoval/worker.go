package adremoval

import (
	"context"
	_ "embed" // worker.py is shipped inside the binary
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/mxpv/podsync/pkg/feed"
)

//go:embed worker.py
var workerScript []byte

// Inference runs the local AI models
type Inference interface {
	Transcribe(ctx context.Context, cfg *feed.AdRemoval, audioPath string) (*Transcript, error)
	// Classify returns for every prompt the probability that the answer is yes
	Classify(ctx context.Context, cfg *feed.AdRemoval, system string, prompts []string) ([]float64, error)
}

// pythonWorker runs every step in a separate process, so model memory is always released
type pythonWorker struct{}

func pythonBinary() string {
	if path := os.Getenv("PODSYNC_PYTHON"); path != "" {
		return path
	}
	return "python3"
}

// CheckDependencies verifies that everything needed for advertisement removal is installed
func CheckDependencies(ctx context.Context) error {
	for _, binary := range []string{"ffmpeg", "ffprobe", pythonBinary()} {
		if _, err := exec.LookPath(binary); err != nil {
			return errors.Wrapf(err, "%s is required for ad removal", binary)
		}
	}
	return pythonWorker{}.run(ctx, "check", nil, nil, nil)
}

func (w pythonWorker) run(ctx context.Context, command string, args []string, input, output interface{}) error {
	dir, err := os.MkdirTemp("", "podsync-worker-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	var (
		script     = filepath.Join(dir, "worker.py")
		inputPath  = filepath.Join(dir, "input.json")
		outputPath = filepath.Join(dir, "output.json")
	)

	if err := os.WriteFile(script, workerScript, 0o600); err != nil {
		return err
	}

	commandArgs := []string{script, command}
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		if err := os.WriteFile(inputPath, data, 0o600); err != nil {
			return err
		}
		commandArgs = append(commandArgs, "--input", inputPath, "--output", outputPath)
	}

	logger := log.StandardLogger().WriterLevel(log.DebugLevel)
	defer logger.Close()

	stderr := &tailBuffer{}
	cmd := exec.CommandContext(ctx, pythonBinary(), append(commandArgs, args...)...)
	cmd.Stdout = logger
	cmd.Stderr = io.MultiWriter(logger, stderr)

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.Wrapf(err, "%s worker failed: %s", command, tail(string(stderr.data)))
	}

	if output == nil {
		return nil
	}

	data, err := os.ReadFile(outputPath)
	if err != nil {
		return errors.Wrapf(err, "%s worker produced no output", command)
	}
	return errors.Wrapf(json.Unmarshal(data, output), "invalid %s worker output", command)
}

type tailBuffer struct {
	data []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	const limit = 4096
	b.data = append(b.data, p...)
	if len(b.data) > limit {
		b.data = b.data[len(b.data)-limit:]
	}
	return len(p), nil
}

func workerArgs(cfg *feed.AdRemoval, model string) []string {
	return []string{
		"--model", model,
		"--device", cfg.Device,
		"--compute-type", cfg.ComputeType,
		"--cache-dir", cfg.CacheDir,
	}
}

func (w pythonWorker) Transcribe(ctx context.Context, cfg *feed.AdRemoval, audioPath string) (*Transcript, error) {
	transcript := &Transcript{}
	input := map[string]string{"audio": audioPath}
	if err := w.run(ctx, "transcribe", workerArgs(cfg, cfg.WhisperModel), input, transcript); err != nil {
		return nil, err
	}
	return transcript, nil
}

func (w pythonWorker) Classify(ctx context.Context, cfg *feed.AdRemoval, system string, prompts []string) ([]float64, error) {
	var output struct {
		Probabilities []float64 `json:"probabilities"`
	}
	input := map[string]interface{}{"system": system, "prompts": prompts}
	if err := w.run(ctx, "classify", workerArgs(cfg, cfg.ClassifierModel), input, &output); err != nil {
		return nil, err
	}
	return output.Probabilities, nil
}
