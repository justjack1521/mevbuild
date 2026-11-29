package patch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	uuid "github.com/satori/go.uuid"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	errVersionMarkerNotInPath = func(path string, marker string) error {
		return fmt.Errorf("version marker %s not found in path %s", path, marker)
	}
	// errFileUnchanged reports a file that is byte identical to the target
	// version, and so needs no patch at all.
	errFileUnchanged = errors.New("file unchanged from target version")
)

type File struct {
	ID           uuid.UUID
	Version      Version
	LocalPath    string
	NormalPath   string
	DownloadPath string
	Checksum     string
	Size         int64
	LastModified time.Time
	InputFiles   []InputPatchFile
	OutputFiles  []OutputPatchFile
}

type InputPatchFile struct {
	ID                uuid.UUID
	Version           Version
	LocalPath         string
	NormalPath        string
	PatchTempFilePath string
}

type OutputPatchFile struct {
	ID                uuid.UUID
	Version           Version
	NormalPath        string
	PatchFileTempPath string
	Checksum          string
	DownloadPath      string
	Size              int64
}

func (x OutputPatchFile) ToString() string {
	return fmt.Sprintf("[Path: %s] [Version: %s] [Checksum: %s] [Size: %d]", x.PatchFileTempPath, x.Version.ToString(), x.Checksum, x.Size)
}

func NewOutputPatchFile(ctx *Context, input InputPatchFile) (OutputPatchFile, error) {

	file, err := os.Open(input.PatchTempFilePath)
	if err != nil {
		return OutputPatchFile{}, err
	}
	defer file.Close()

	stats, err := file.Stat()
	if err != nil {
		return OutputPatchFile{}, err
	}

	var hash = sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return OutputPatchFile{}, err
	}

	var checksum = hex.EncodeToString(hash.Sum(nil))

	download, err := url.JoinPath(ctx.Configuration.Host, "downloads", ctx.Configuration.AppName, "patch", input.NormalPath, file.Name())
	if err != nil {
		return OutputPatchFile{}, err
	}

	return OutputPatchFile{
		ID:                input.ID,
		Version:           input.Version,
		NormalPath:        input.NormalPath,
		PatchFileTempPath: input.PatchTempFilePath,
		DownloadPath:      download,
		Checksum:          checksum,
		Size:              stats.Size(),
	}, nil

}

func (f *File) ToString() string {
	return fmt.Sprintf("[Local Path: %s] [Normal Path: %s] [Size: %d] [Checksum: %s]", f.LocalPath, f.NormalPath, f.Size, f.Checksum)
}

func NewFile(ctx *Context, path string) (*File, error) {

	stats, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	checksum, err := GetChecksum(path)
	if err != nil {
		return nil, err
	}

	var normalised = filepath.ToSlash(path)
	var marker = ctx.Version.ToString()

	var index = strings.Index(normalised, marker)
	if index == -1 {
		return nil, errVersionMarkerNotInPath(path, marker)
	}
	var start = index + len(marker) + 1
	var normal = normalised[start:]

	download, err := url.JoinPath(ctx.Configuration.Host, "downloads", ctx.Configuration.AppName, "source", normal)
	if err != nil {
		return nil, err
	}

	return &File{
		ID:           uuid.NewV4(),
		Version:      ctx.Version,
		LocalPath:    path,
		NormalPath:   normal,
		DownloadPath: download,
		Checksum:     checksum,
		Size:         stats.Size(),
		LastModified: stats.ModTime().UTC(),
	}, nil

}

// FindPreviousFileVersion locates this file inside a previous version's source
// tree so a diff can be built against it.
//
// A file that is byte identical in both versions needs no patch: the client
// already holds content matching the new manifest checksum, so it categorises
// the file as up to date and never looks for a patch entry. Diffing those
// anyway costs an hdiffz process per file per version and puts a redundant
// entry in every bundle, so they report errFileUnchanged instead.
func (f *File) FindPreviousFileVersion(configuration Configuration, version Version) (InputPatchFile, error) {
	var path = filepath.Join(configuration.SourceInputPath(), version.ToString(), f.NormalPath)
	stats, err := os.Stat(path)
	if err != nil {
		return InputPatchFile{}, err
	}

	// Size is the cheap discriminator — files of differing length cannot be
	// identical, and hashing is the part that costs real time.
	if stats.Size() == f.Size {
		checksum, err := GetChecksum(path)
		if err != nil {
			return InputPatchFile{}, err
		}
		if checksum == f.Checksum {
			return InputPatchFile{}, errFileUnchanged
		}
	}

	var result = InputPatchFile{
		ID:         f.ID,
		Version:    version,
		LocalPath:  path,
		NormalPath: f.NormalPath,
	}
	result.PatchTempFilePath = f.CreatePatchFilePath(configuration, result)
	return result, nil

}
