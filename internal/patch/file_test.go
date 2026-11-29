package patch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// mountFixture writes content into a previous version's source tree and
// returns a configuration pointing at it, plus a File describing the target
// version's copy of the same path.
func mountFixture(t *testing.T, previous string, target string) (Configuration, *File, Version) {
	t.Helper()

	var root = t.TempDir()
	var configuration = Configuration{AppName: "app", Source: root, Suffix: "jdf"}

	version, err := NewVersion("1.0.0")
	if err != nil {
		t.Fatalf("parsing version: %v", err)
	}

	var path = filepath.Join(configuration.SourceInputPath(), version.ToString(), "data", "asset.bundle")
	if err := os.MkdirAll(filepath.Dir(path), os.ModePerm); err != nil {
		t.Fatalf("creating fixture dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(previous), 0644); err != nil {
		t.Fatalf("writing fixture: %v", err)
	}

	var sum = sha256.Sum256([]byte(target))
	var file = &File{
		NormalPath: "data/asset.bundle",
		Size:       int64(len(target)),
		Checksum:   hex.EncodeToString(sum[:]),
	}

	return configuration, file, version
}

// A file that is byte identical in both versions needs no patch at all, so it
// must be reported as unchanged rather than mounted for diffing.
func TestFindPreviousFileVersionSkipsIdenticalFile(t *testing.T) {
	configuration, file, version := mountFixture(t, "unity bundle payload", "unity bundle payload")

	_, err := file.FindPreviousFileVersion(configuration, version)
	if !errors.Is(err, errFileUnchanged) {
		t.Fatalf("expected errFileUnchanged for identical file, got %v", err)
	}
}

// Equal length is not equal content — the checksum is what decides, so a file
// edited in place without changing size must still be mounted.
func TestFindPreviousFileVersionMountsSameSizeDifferentContent(t *testing.T) {
	configuration, file, version := mountFixture(t, "unity bundle payload", "unity bundle PAYLOAD")

	result, err := file.FindPreviousFileVersion(configuration, version)
	if err != nil {
		t.Fatalf("expected same-size differing file to mount, got %v", err)
	}
	if result.NormalPath != file.NormalPath {
		t.Errorf("NormalPath = %q, want %q", result.NormalPath, file.NormalPath)
	}
	if result.Version != version {
		t.Errorf("Version = %v, want %v", result.Version, version)
	}
	if result.PatchTempFilePath == "" {
		t.Error("PatchTempFilePath not set")
	}
}

func TestFindPreviousFileVersionMountsChangedFile(t *testing.T) {
	configuration, file, version := mountFixture(t, "old payload", "a longer new payload")

	result, err := file.FindPreviousFileVersion(configuration, version)
	if err != nil {
		t.Fatalf("expected changed file to mount, got %v", err)
	}
	if result.LocalPath == "" {
		t.Error("LocalPath not set")
	}
}

// A file with no counterpart in the previous version cannot be diffed, and is
// reported distinctly from an unchanged one so the caller can count it apart.
func TestFindPreviousFileVersionReportsMissingFile(t *testing.T) {
	configuration, file, version := mountFixture(t, "payload", "payload")
	file.NormalPath = "data/absent.bundle"

	_, err := file.FindPreviousFileVersion(configuration, version)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for absent file, got %v", err)
	}
	if errors.Is(err, errFileUnchanged) {
		t.Error("missing file must not report as unchanged")
	}
}
