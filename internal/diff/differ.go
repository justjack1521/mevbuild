package diff

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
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
}

func NewDiffer(verbose int, timeout int) *Differ {
	return &Differ{VerboseLevel: verbose, Timeout: time.Duration(timeout) * time.Second}
}

func (d *Differ) CreateBinaryDiff(file File) error {

	var dir = filepath.Dir(file.PatchFilePath)
	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		return errFailedCreateBinaryDiff(file, errFailedCreateOrFindPath(err))
	}

	if d.VerboseLevel > 0 {
		fmt.Println(fmt.Sprintf("directory created or already exists: %s", dir))

	}

	ctx, cancel := context.WithTimeout(context.Background(), d.Timeout)
	defer cancel()

	var args = []string{"-m-6", "-SD", "-d"}

	args = append(args, file.OriginFilePath, file.NewFilePath, file.PatchFilePath)

	var cmd = exec.CommandContext(ctx, "C:\\hdiffpatch\\hdiffz.exe", args...)
	fmt.Println(cmd.String())

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to apply patch: %w; stderr: %s", err, stderr.String())
	}

	return nil

}

type File struct {
	OriginFilePath string
	NewFilePath    string
	PatchFilePath  string
}
