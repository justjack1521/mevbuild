package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/justjack1521/mevbuild/internal/log"
	"github.com/justjack1521/mevbuild/internal/patch"
)

const importUsage = `mevbuild import -build <BuildScript output folder> [-t game]

Copies a Windows player built by BuildScript into <source>/<app>/in/<version>/,
the folder the patch run reads, with the version taken from its build.json.
Leaves out build.json, the Addressables buildlayout.txt BuildScript keeps
beside it, and the *_DoNotShip folders (Burst debug information), none of
which may reach players. Refuses to replace a version already there, and
warns when the build was made from uncommitted changes.
`

// buildRecord is the part of BuildScript's build.json the import checks.
type buildRecord struct {
	Target  string `json:"target"`
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Dirty   bool   `json:"dirty"`
	Player  string `json:"player"`
	PatchID string `json:"patchId"`
}

const buildRecordName = "build.json"

// buildLayoutName is the Addressables build layout BuildScript copies into the
// build folder as a record of that build's bundles; players never need it.
const buildLayoutName = "buildlayout.txt"

// shipped reports whether a path in the build output (relative, forward
// slashes) belongs in the player that goes to patching.
func shipped(rel string, dir bool) bool {
	if rel == buildRecordName || rel == buildLayoutName {
		return false
	}
	if dir && strings.HasSuffix(filepath.Base(rel), "_DoNotShip") {
		return false
	}
	return true
}

func runImport(args []string) {
	fset := flag.NewFlagSet("import", flag.ExitOnError)
	fset.Usage = func() { fmt.Fprint(fset.Output(), importUsage); fset.PrintDefaults() }
	app := fset.String("t", "game", "application to import into")
	build := fset.String("build", "", "BuildScript output folder (holds build.json and the player)")
	_ = fset.Parse(args)

	if *build == "" {
		fset.Usage()
		os.Exit(2)
	}

	log.Banner("mevbuild", "import player build")

	configuration, err := patch.NewConfiguration(*app)
	if err != nil {
		log.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(*build, buildRecordName))
	if err != nil {
		log.Fatal(fmt.Errorf("reading %s: %w", buildRecordName, err))
	}
	var record buildRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		log.Fatal(fmt.Errorf("parsing %s: %w", buildRecordName, err))
	}
	version, err := patch.NewVersion(record.Version)
	if err != nil {
		log.Fatal(fmt.Errorf("%s version: %w", buildRecordName, err))
	}

	log.KeyVal("Build", *build)
	log.KeyVal("Version", version.ToString())
	log.KeyVal("Target", record.Target)
	log.KeyVal("Commit", record.Commit)
	log.KeyVal("Patch id", record.PatchID)

	if record.Target != "StandaloneWindows64" {
		log.Fatal(fmt.Errorf("build target is %s; only Windows players are patched", record.Target))
	}
	if _, err := os.Stat(filepath.Join(*build, record.Player)); err != nil {
		log.Fatal(fmt.Errorf("player %s is not in the build folder: %w", record.Player, err))
	}
	if record.Dirty {
		log.Warn("The build was made from uncommitted changes, so no commit reproduces it")
	}

	dest := filepath.Join(configuration.SourceInputPath(), version.ToString())
	log.KeyVal("Destination", dest)
	if _, err := os.Stat(dest); err == nil {
		log.Fatal(fmt.Errorf("%s already exists; a version's input is never replaced (use a new version)", dest))
	} else if !os.IsNotExist(err) {
		log.Fatal(err)
	}

	// Copied beside the destination and renamed into place at the end, so a
	// failed copy never leaves a half-filled folder that looks like a version.
	staging := dest + ".importing"
	if err := os.RemoveAll(staging); err != nil {
		log.Fatal(err)
	}
	log.Step("Copying the player")
	files, bytes, err := copyShipped(*build, staging)
	if err != nil {
		_ = os.RemoveAll(staging)
		log.Fatal(err)
	}
	if err := os.Rename(staging, dest); err != nil {
		_ = os.RemoveAll(staging)
		log.Fatal(fmt.Errorf("moving the copy into place: %w", err))
	}
	log.Success("Imported %d files (%s) as %s", files, log.HumanBytes(bytes), version.ToString())
}

func copyShipped(src, dst string) (int, int64, error) {
	var files int
	var bytes int64
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		if !shipped(filepath.ToSlash(rel), d.IsDir()) {
			if d.IsDir() {
				log.Detail("skipped %s", rel)
				return filepath.SkipDir
			}
			log.Detail("skipped %s", rel)
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", rel)
		}
		n, err := copyFile(path, target)
		if err != nil {
			return fmt.Errorf("copying %s: %w", rel, err)
		}
		files++
		bytes += n
		return nil
	})
	return files, bytes, err
}

func copyFile(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}
