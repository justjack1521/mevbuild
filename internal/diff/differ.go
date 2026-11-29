package diff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/justjack1521/mevbuild/internal/log"
)

var (
	errFailedCreateBinaryDiff = func(file File, err error) error {
		return fmt.Errorf("failed to create binary diff for file %s: %w", file.PatchFilePath, err)
	}
	errFailedCreateOrFindPath = func(err error) error {
		return fmt.Errorf("failed to create of find output path %w", err)
	}
)

type Differ struct {
	VerboseLevel int
	Timeout      time.Duration
	// Threads is the value passed to hdiffz -p. hdiffz defaults to -p-4, which
	// multiplies against the worker pool running these processes, so the caller
	// sets this explicitly rather than letting hdiffz decide.
	Threads int
	// StreamThreshold is the input size at or above which -s (stream) mode is
	// used instead of -m (in memory). -m needs newSize+oldSize*5 bytes of RAM
	// per process; on large inputs several of those at once exhaust the machine
	// and hdiffz dies. Zero disables the switch.
	StreamThreshold int64
}

func NewDiffer(verbose int, timeout int, threads int, streamThreshold int64) *Differ {
	return &Differ{
		VerboseLevel:    verbose,
		Timeout:         time.Duration(timeout) * time.Second,
		Threads:         threads,
		StreamThreshold: streamThreshold,
	}
}

// CreateBinaryDiff runs hdiffz for a single file pair. Cancelling parent kills
// the child process, so an interrupted build does not leave hdiffz running.
func (d *Differ) CreateBinaryDiff(parent context.Context, file File) error {

	var dir = filepath.Dir(file.PatchFilePath)
	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		return errFailedCreateBinaryDiff(file, errFailedCreateOrFindPath(err))
	}

	if d.VerboseLevel > 0 {
		log.Detail("output dir ready: %s", dir)
	}

	ctx, cancel := context.WithTimeout(parent, d.Timeout)
	defer cancel()

	var args = d.arguments(file)

	var cmd = exec.CommandContext(ctx, "C:\\hdiffpatch\\hdiffz.exe", args...)
	if d.VerboseLevel > 0 {
		log.Detail("%s", cmd.String())
	}

	// hdiffz reports its own failures on stdout, not stderr, so both streams go
	// into the same buffer — reading only stderr leaves an exit status with no
	// explanation attached to it.
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output

	if err := cmd.Run(); err != nil {
		return errFailedCreateBinaryDiff(file, d.runError(ctx, parent, err, output.String()))
	}

	return nil

}

// arguments builds the hdiffz command line for one file pair.
func (d *Differ) arguments(file File) []string {

	var args = make([]string, 0, 6)

	if d.useStreamMode(file) {
		// Stream mode holds only a block index in memory rather than the whole
		// input. Patches come out slightly larger; the build finishes.
		args = append(args, "-s-64")
	} else {
		args = append(args, "-m-6")
	}

	args = append(args, "-SD")

	if d.Threads > 0 {
		args = append(args, fmt.Sprintf("-p-%d", d.Threads))
	}

	// -d skips the patch-check pass, which would otherwise re-read both inputs
	// and apply the diff again for every file. -f overwrites a stale temp file
	// left by an earlier run; without it hdiffz exits non-zero on an existing
	// output path.
	args = append(args, "-d", "-f")

	return append(args, file.OriginFilePath, file.NewFilePath, file.PatchFilePath)

}

func (d *Differ) useStreamMode(file File) bool {

	if d.StreamThreshold <= 0 {
		return false
	}

	for _, path := range []string{file.OriginFilePath, file.NewFilePath} {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if info.Size() >= d.StreamThreshold {
			return true
		}
	}

	return false

}

// runError turns an exec failure into something actionable: a cancelled or
// timed out build reads very differently from hdiffz rejecting its input, and
// a bare "exit status 1" distinguishes neither.
func (d *Differ) runError(ctx context.Context, parent context.Context, err error, output string) error {

	if parent.Err() != nil {
		return fmt.Errorf("build cancelled: %w", parent.Err())
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("hdiffz timed out after %s (raise differ.timeout): %w", d.Timeout, err)
	}

	var trimmed = strings.TrimSpace(output)
	if trimmed == "" {
		return fmt.Errorf("hdiffz failed with no output (%w) — usually memory exhaustion; "+
			"lower differ.workers or differ.stream_threshold_mb", err)
	}

	return fmt.Errorf("hdiffz failed: %w; output: %s", err, trimmed)

}

type File struct {
	OriginFilePath string
	NewFilePath    string
	PatchFilePath  string
}
