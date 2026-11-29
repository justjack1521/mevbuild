package patch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"

	"golang.org/x/sync/errgroup"

	"github.com/justjack1521/mevbuild/internal/diff"
	"github.com/justjack1521/mevbuild/internal/log"
	"github.com/justjack1521/mevbuild/internal/ui"
)

type Context struct {
	Version       Version
	Rebase        Version
	Previous      []Version
	Configuration Configuration
	Files         []*File
}

func NewContext(parent context.Context, configuration Configuration, target Version, rebase Version, previous []Version) (*Context, error) {

	var paths = make([]string, 0)

	var current = filepath.Join(configuration.SourceInputPath(), target.ToString())

	log.Step("Scanning %s", current)

	if err := filepath.WalkDir(current, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() == false {
			paths = append(paths, path)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("walking source files in %s: %w", current, err)
	}

	var actual = make([]Version, 0)
	for _, pre := range previous {
		var path = filepath.Join(configuration.SourceInputPath(), pre.ToString())
		if _, err := os.Stat(path); err != nil {
			continue
		}
		actual = append(actual, pre)
	}

	var ctx = &Context{
		Configuration: configuration,
		Version:       target,
		Rebase:        rebase,
		Previous:      actual,
		Files:         make([]*File, len(paths)),
	}

	// Checksumming every file is the first thing that takes real time, so it
	// gets a progress phase. Each worker writes to its own slot, keeping the
	// result in the same order the walk produced.
	phase := ui.Begin("Hashing files", target.ToString(), len(paths))
	defer phase.End()

	group, gctx := errgroup.WithContext(parent)
	group.SetLimit(configuration.HashWorkers())

	for index, path := range paths {
		group.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			file, err := NewFile(ctx, path)
			if err != nil {
				return err
			}
			ctx.Files[index] = file
			phase.Advance(file.NormalPath)
			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return nil, err
	}

	return ctx, nil

}

func (f *File) CreatePatchFileName(c Configuration, input InputPatchFile) string {
	return fmt.Sprintf("%s_%s_%s.%s", input.ID.String(), input.Version.ToString(), f.Version.ToString(), c.Suffix)
}

func (f *File) CreatePatchFilePath(c Configuration, input InputPatchFile) string {
	return filepath.Join(c.SourceOutputPath(), "temp", f.Version.ToString(), f.CreatePatchFileName(c, input))
}

func (c *Context) NewBundler() *Bundler {

	var bundler = &Bundler{
		Configuration: c.Configuration,
		Target:        c.Version,
		Patches:       make(map[Version][]OutputPatchFile),
		// Map iteration order is random; keep the ascending version order so
		// bundles are built and reported deterministically.
		Order: append([]Version(nil), c.Previous...),
	}

	for _, previous := range c.Previous {
		bundler.Patches[previous] = make([]OutputPatchFile, 0)
	}

	for _, file := range c.Files {
		for _, p := range file.OutputFiles {
			bundler.Patches[p.Version] = append(bundler.Patches[p.Version], p)
		}
	}

	return bundler

}

// CreatePatchFiles produces a binary diff for every (file, previous version)
// pair. This is the longest phase of a build — each unit of work spawns an
// hdiffz process — so the pairs are flattened into a single job list and run
// across a bounded pool. The first failure cancels the rest.
func (c *Context) CreatePatchFiles(parent context.Context) error {

	var differ = diff.NewDiffer(
		c.Configuration.Differ.VerboseLevel,
		c.Configuration.Differ.Timeout,
		c.Configuration.DifferThreads(),
		c.Configuration.DifferStreamThreshold(),
	)

	type job struct {
		file  *File
		slot  int
		input InputPatchFile
	}

	var jobs = make([]job, 0)

	for _, file := range c.Files {
		// Pre-size the results so workers can fill their own slot instead of
		// appending to a slice shared across goroutines.
		file.OutputFiles = make([]OutputPatchFile, len(file.InputFiles))
		for slot, input := range file.InputFiles {
			jobs = append(jobs, job{file: file, slot: slot, input: input})
		}
	}

	phase := ui.Begin("Binary diffs", c.Version.ToString(), len(jobs))
	defer phase.End()

	group, gctx := errgroup.WithContext(parent)
	group.SetLimit(c.Configuration.DifferWorkers())

	for _, j := range jobs {
		group.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}

			var input = diff.File{
				OriginFilePath: j.input.LocalPath,
				NewFilePath:    j.file.LocalPath,
				PatchFilePath:  j.input.PatchTempFilePath,
			}

			if err := differ.CreateBinaryDiff(gctx, input); err != nil {
				return err
			}

			output, err := NewOutputPatchFile(c, j.input)
			if err != nil {
				return err
			}

			j.file.OutputFiles[j.slot] = output
			phase.Advance(j.input.NormalPath)
			return nil
		})
	}

	return group.Wait()

}

// MountPrePatchFiles pairs every file with its counterpart in each previous
// version, discarding the pairs that need no work. Mounting now hashes any
// same-sized candidate to find unchanged files, which is disk bound, so the
// files are walked across a pool; each goroutine owns one file's InputFiles,
// and the versions within a file stay in c.Previous order.
func (c *Context) MountPrePatchFiles() error {

	var counter, skipped, unchanged atomic.Int64

	phase := ui.Begin("Mounting pre-patch files", "", len(c.Files))
	defer phase.End()

	group := new(errgroup.Group)
	group.SetLimit(c.Configuration.HashWorkers())

	for _, file := range c.Files {
		group.Go(func() error {
			defer phase.Advance(file.NormalPath)
			for _, version := range c.Previous {
				previous, err := file.FindPreviousFileVersion(c.Configuration, version)
				if err != nil {
					switch {
					case errors.Is(err, os.ErrNotExist):
						skipped.Add(1)
					case errors.Is(err, errFileUnchanged):
						unchanged.Add(1)
					default:
						return err
					}
					continue
				}
				file.InputFiles = append(file.InputFiles, previous)
				counter.Add(1)
			}
			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return err
	}

	log.Success("%d files mounted for patching across %d version(s)", counter.Load(), len(c.Previous))
	if unchanged.Load() > 0 {
		log.Info("%d file/version pairs skipped (identical to target — no patch needed)", unchanged.Load())
	}
	if skipped.Load() > 0 {
		log.Info("%d file/version pairs skipped (no prior version on disk)", skipped.Load())
	}

	return nil

}
