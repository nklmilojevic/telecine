package mediainfo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

const (
	// DefaultBinary is the default ffprobe executable name looked up on PATH.
	DefaultBinary = "ffprobe"
	// DefaultTimeout bounds how long a single ffprobe invocation may run.
	DefaultTimeout = 30 * time.Second
	// DefaultMaxOutputBytes caps ffprobe stdout at 4 MiB.
	DefaultMaxOutputBytes int64 = 4 << 20
	// DefaultMaxStderrBytes caps ffprobe stderr captured for diagnostics.
	DefaultMaxStderrBytes int64 = 64 << 10
	// CurrentSchemaRevision matches Radarr's MediaInfo schema revision.
	CurrentSchemaRevision = 16
)

var (
	// ErrOutputTooLarge indicates ffprobe stdout exceeded the configured byte limit.
	ErrOutputTooLarge = errors.New("ffprobe output exceeded byte limit")
	// ErrInvalidMediaFile indicates the target path is missing or not a regular file.
	ErrInvalidMediaFile = errors.New("invalid media file")
)

// Prober inspects media files and returns structured technical metadata.
type Prober interface {
	Probe(ctx context.Context, filePath string) (*domain.MediaInfo, error)
}

// FFProbe invokes the ffprobe CLI without a shell and parses its JSON output.
type FFProbe struct {
	Binary         string
	Timeout        time.Duration
	MaxOutputBytes int64
}

// Option configures an FFProbe instance.
type Option func(*FFProbe)

// WithBinary overrides the ffprobe binary path or name.
func WithBinary(bin string) Option {
	return func(p *FFProbe) {
		p.Binary = bin
	}
}

// WithTimeout overrides the per-invocation execution timeout.
func WithTimeout(d time.Duration) Option {
	return func(p *FFProbe) {
		p.Timeout = d
	}
}

// WithMaxOutputBytes overrides the maximum allowed stdout byte size.
func WithMaxOutputBytes(n int64) Option {
	return func(p *FFProbe) {
		p.MaxOutputBytes = n
	}
}

// NewFFProbe constructs an FFProbe prober with safe defaults.
func NewFFProbe(opts ...Option) *FFProbe {
	p := &FFProbe{
		Binary:         DefaultBinary,
		Timeout:        DefaultTimeout,
		MaxOutputBytes: DefaultMaxOutputBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// Probe executes ffprobe directly with explicit argv and bounded stdout/stderr readers.
func (p *FFProbe) Probe(ctx context.Context, filePath string) (*domain.MediaInfo, error) {
	if strings.TrimSpace(filePath) == "" {
		return nil, fmt.Errorf("%w: empty file path", ErrInvalidMediaFile)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidMediaFile, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%w: %q is a directory", ErrInvalidMediaFile, filePath)
	}

	bin := p.Binary
	if strings.TrimSpace(bin) == "" {
		bin = DefaultBinary
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	maxBytes := p.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stdoutData, err := runFFProbe(
		probeCtx,
		cancel,
		bin,
		maxBytes,
		filePath,
		"-v", "quiet",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"--",
		filePath,
	)
	if err != nil {
		return nil, err
	}

	raw, err := decodeFFProbeJSON(stdoutData)
	if err != nil {
		return nil, fmt.Errorf("parse ffprobe output for %q: %w", filePath, err)
	}

	if selector, needFrames := primaryVideoFrameProbeSelector(raw); needFrames {
		frameData, frameErr := runFFProbe(
			probeCtx,
			cancel,
			bin,
			maxBytes,
			filePath,
			"-v", "quiet",
			"-print_format", "json",
			"-select_streams", selector,
			"-read_intervals", "%+#1",
			"-show_entries", "frame_side_data=side_data_type",
			"--",
			filePath,
		)
		if frameErr != nil {
			if errors.Is(frameErr, ErrOutputTooLarge) ||
				errors.Is(frameErr, context.Canceled) ||
				errors.Is(frameErr, context.DeadlineExceeded) ||
				probeCtx.Err() != nil {
				return nil, frameErr
			}
		} else if frameOut, parseErr := decodeFFProbeJSON(frameData); parseErr == nil && len(frameOut.Frames) > 0 {
			raw.Frames = frameOut.Frames
		}
	}

	return parseFFProbeOutput(raw), nil
}

func runFFProbe(
	probeCtx context.Context,
	cancel context.CancelFunc,
	bin string,
	maxBytes int64,
	filePath string,
	args ...string,
) ([]byte, error) {
	if err := probeCtx.Err(); err != nil {
		return nil, fmt.Errorf("ffprobe %q timed out or cancelled: %w", filePath, err)
	}

	// Never invoke a shell; pass explicit argv directly to exec.CommandContext.
	cmd := exec.CommandContext(probeCtx, bin, args...)
	cmd.WaitDelay = 250 * time.Millisecond

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("create ffprobe stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("create ffprobe stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		if probeCtx.Err() != nil {
			return nil, fmt.Errorf("ffprobe %q timed out or cancelled: %w", filePath, probeCtx.Err())
		}
		return nil, fmt.Errorf("start ffprobe: %w", err)
	}

	var (
		stderrBuf bytes.Buffer
		stderrErr error
		wg        sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, stderrErr = io.Copy(&stderrBuf, io.LimitReader(stderrPipe, DefaultMaxStderrBytes))
		_, _ = io.Copy(io.Discard, stderrPipe)
	}()

	stdoutData, stdoutErr := io.ReadAll(io.LimitReader(stdoutPipe, maxBytes+1))
	tooLarge := int64(len(stdoutData)) > maxBytes
	if tooLarge {
		cancel()
		_, _ = io.Copy(io.Discard, stdoutPipe)
	}

	wg.Wait()
	waitErr := cmd.Wait()

	if tooLarge {
		return nil, fmt.Errorf("%w: max %d bytes", ErrOutputTooLarge, maxBytes)
	}
	if probeCtx.Err() != nil {
		return nil, fmt.Errorf("ffprobe %q timed out or cancelled: %w", filePath, probeCtx.Err())
	}
	if stdoutErr != nil {
		return nil, fmt.Errorf("read ffprobe stdout: %w", stdoutErr)
	}
	if stderrErr != nil {
		return nil, fmt.Errorf("read ffprobe stderr: %w", stderrErr)
	}
	if waitErr != nil {
		stderrMsg := strings.TrimSpace(stderrBuf.String())
		if stderrMsg != "" {
			return nil, fmt.Errorf("ffprobe failed for %q: %w (%s)", filePath, waitErr, stderrMsg)
		}
		return nil, fmt.Errorf("ffprobe failed for %q: %w", filePath, waitErr)
	}

	return stdoutData, nil
}
