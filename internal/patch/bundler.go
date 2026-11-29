package patch

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	"golang.org/x/sync/errgroup"

	"github.com/justjack1521/mevbuild/internal/log"
	"github.com/justjack1521/mevbuild/internal/ui"
)

type Bundler struct {
	Configuration Configuration
	Target        Version
	Patches       map[Version][]OutputPatchFile
	// Order lists the versions in Patches in ascending order.
	Order []Version
}

type BundleFile struct {
	Version      Version
	LocalPath    string
	DownloadPath string
	Size         int64
	Checksum     string
}

// BuildPatchFiles writes one zip bundle per source version. Bundles are
// independent, so they are built in parallel; progress is tracked across the
// total number of patch files going into them.
//
// built, when non-nil, is called with each bundle as soon as it is on disk and
// checksummed, so the caller can start uploading it while the remaining
// bundles are still being written. It may be called from several goroutines
// at once. The returned slice is in b.Order regardless.
func (b *Bundler) BuildPatchFiles(parent context.Context, built func(BundleFile)) ([]BundleFile, error) {

	var total int
	for _, version := range b.Order {
		total += len(b.Patches[version])
	}

	phase := ui.Begin("Bundling", b.Target.ToString(), total)
	defer phase.End()

	var files = make([]BundleFile, len(b.Order))

	group, gctx := errgroup.WithContext(parent)
	group.SetLimit(b.Configuration.DifferWorkers())

	for index, version := range b.Order {
		group.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			file, err := b.BundlePatchVersionFiles(phase, version, b.Target, b.Patches[version])
			if err != nil {
				return err
			}
			files[index] = file
			if built != nil {
				built(file)
			}
			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return nil, err
	}

	return files, nil
}

func (b *Bundler) BundlePatchVersionFiles(phase *ui.Phase, from Version, to Version, files []OutputPatchFile) (BundleFile, error) {

	var file = fmt.Sprintf("%s_patch.bin", from.ToString())

	download, err := url.JoinPath(b.Configuration.Host, "downloads", b.Configuration.AppName, "patch", to.ToString(), file)
	if err != nil {
		return BundleFile{}, err
	}

	var path = filepath.Join(b.Configuration.SourceOutputPath(), to.ToString(), file)

	if err := os.MkdirAll(filepath.Dir(path), os.ModePerm); err != nil {
		return BundleFile{}, fmt.Errorf("failed to create directory for patch file bundle: %w", err)
	}

	bundle, err := os.Create(path)
	if err != nil {
		return BundleFile{}, fmt.Errorf("failed to create patch file bundle: %w", err)
	}
	defer bundle.Close()

	var writer = zip.NewWriter(bundle)

	for _, f := range files {
		_, err := b.BundlePatchFile(phase, b.Configuration, writer, f)
		if err != nil {
			writer.Close()
			return BundleFile{}, err
		}
	}

	// The zip central directory is only written on Close, and Close only
	// flushes as far as the underlying file. Both have to complete before the
	// bundle is stat'd and hashed, or the manifest records the size and
	// checksum of a truncated file that no client can verify.
	if err := writer.Close(); err != nil {
		return BundleFile{}, fmt.Errorf("failed to finalise patch file bundle %s: %w", path, err)
	}
	if err := bundle.Close(); err != nil {
		return BundleFile{}, fmt.Errorf("failed to close patch file bundle %s: %w", path, err)
	}

	info, err := os.Stat(path)
	if err != nil {
		return BundleFile{}, err
	}

	checksum, err := GetChecksum(path)
	if err != nil {
		return BundleFile{}, err
	}

	log.Success("Bundle %s → %s created (%s)", from.ToString(), to.ToString(), log.HumanBytes(info.Size()))
	log.Detail("%s", path)

	return BundleFile{
		Version:      from,
		LocalPath:    path,
		DownloadPath: download,
		Size:         info.Size(),
		Checksum:     checksum,
	}, nil

}

func (b *Bundler) BundlePatchFile(phase *ui.Phase, c Configuration, w *zip.Writer, output OutputPatchFile) (int64, error) {

	defer phase.Advance(output.NormalPath)

	file, err := os.Open(output.PatchFileTempPath)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return 0, err
	}

	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return 0, err
	}
	header.Name = fmt.Sprintf("%s.%s", output.ID.String(), c.Suffix)
	header.Method = zip.Deflate

	writer, err := w.CreateHeader(header)
	if err != nil {
		return 0, err
	}

	count, err := io.Copy(writer, file)
	if err != nil {
		return 0, err
	}

	os.Remove(output.PatchFileTempPath)

	return count, nil

}
