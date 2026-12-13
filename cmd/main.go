package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"golang.org/x/sync/errgroup"

	"github.com/justjack1521/mevbuild/internal/log"
	"github.com/justjack1521/mevbuild/internal/manifest"
	"github.com/justjack1521/mevbuild/internal/patch"
	"github.com/justjack1521/mevbuild/internal/ui"
	"github.com/justjack1521/mevbuild/internal/upload"
)

func main() {
	// Subcommands; with none, the patch run below takes -t, -v and -r as before.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "bundles":
			runBundles(os.Args[2:])
			return
		case "import":
			runImport(os.Args[2:])
			return
		case "apk":
			runAPK(os.Args[2:])
			return
		case "prune":
			runPrune(os.Args[2:])
			return
		}
	}

	var t string
	var v string
	var r string
	var j int

	flag.StringVar(&t, "t", "", "target application name")
	flag.StringVar(&v, "v", "", "current patch target version")
	flag.StringVar(&r, "r", "", "rebase version (patches will be built from this version up to target)")
	flag.IntVar(&j, "j", 0, "worker count for diffing and uploading (0 = auto)")
	flag.Parse()

	if t == "" || v == "" || r == "" {
		flag.Usage()
		log.Fatal(fmt.Errorf("flags -t, -v and -r are required"))
	}

	// The renderer owns the terminal until Stop; the context it hands back is
	// cancelled if the user interrupts, so in-flight phases can unwind.
	ctx := ui.Start(context.Background())
	defer ui.Stop()

	log.Banner("mevbuild", "patch builder")

	// ── Configuration ───────────────────────────────────────────────────────
	log.Section("Configuration")

	configuration, err := patch.NewConfiguration(t)
	if err != nil {
		log.Fatal(err)
	}

	if j > 0 {
		configuration.Differ.Workers = j
		configuration.Storage.Workers = j
	}

	log.KeyVal("Application", t)
	log.KeyVal("Remote host", configuration.Host)
	log.KeyVal("Source path", configuration.Source)
	log.KeyVal("Workers", fmt.Sprintf("%d diff x %d thread(s) / %d upload / %d copy",
		configuration.DifferWorkers(), configuration.DifferThreads(), configuration.UploadWorkers(), configuration.CopyWorkers()))

	log.Step("Testing configuration (verifying source and pinging host)")
	if err := configuration.Test(); err != nil {
		log.Fatal(err)
	}
	log.Success("Configuration test passed")

	// ── Versions ────────────────────────────────────────────────────────────
	log.Section("Versions")

	version, err := patch.NewVersion(v)
	if err != nil {
		log.Fatal(err)
	}

	rebase, err := patch.NewVersion(r)
	if err != nil {
		log.Fatal(err)
	}

	// Fetch all released versions from the remote API.
	log.Step("Fetching released versions for %s", t)
	released, err := patch.FetchReleasedVersions(t)
	if err != nil {
		log.Fatal(err)
	}
	log.Success("%d released versions found", len(released))

	// Filter to versions between rebase and target.
	previous := patch.VersionsBetween(released, rebase, version)

	log.KeyVal("Target", version.ToString())
	log.KeyVal("Rebase", rebase.ToString())
	log.KeyVal("New minor", fmt.Sprintf("%v", version.IsNewMinorVersion()))
	log.Info("Building patches for %d previous version(s)", len(previous))
	for _, prev := range previous {
		log.Detail("← %s", prev.ToString())
	}

	// ── Files ───────────────────────────────────────────────────────────────
	log.Section("Files")

	build, err := patch.NewContext(ctx, configuration, version, rebase, previous)
	if err != nil {
		log.Fatal(err)
	}
	log.Success("%d files found in version %s", len(build.Files), build.Version.ToString())

	// ── Upload (background) ─────────────────────────────────────────────────
	//
	// The source sync depends only on the file list and its checksums, so it
	// starts now and runs for the whole of the diff pass — the network is busy
	// while the CPUs are. Bundles follow the same idea: each one is uploaded
	// as soon as the bundler finishes writing it. Only the manifest has to
	// wait for everything else, since it is what clients read to find the rest.
	//
	// A failure in either upload cancels the other via uploads' context; the
	// build itself keeps its own context, so a diff error is reported as such
	// rather than as a cancellation, and the uploads' error is surfaced when
	// the group is waited on below.
	log.Section("Upload")

	uploader, err := upload.NewUploader(configuration, version.ToString())
	if err != nil {
		log.Fatal(err)
	}

	// Load checksums from the latest released version's manifest to determine
	// which files can be server-side copied vs uploaded. The latest release
	// shares the most files with the target, so it yields the most copies.
	// Falls back to the rebase version when nothing has been released since.
	prevVersion := rebase.ToString()
	if len(previous) > 0 {
		prevVersion = previous[len(previous)-1].ToString()
	}
	log.KeyVal("Copy source", prevVersion)
	prevChecksums, err := upload.LoadManifestChecksums(configuration.SourceOutputPath(), prevVersion)
	if err != nil {
		log.Warn("Could not load previous manifest checksums: %v — uploading all files", err)
		prevChecksums = nil
	}

	uploads, uctx := errgroup.WithContext(ctx)

	uploads.Go(func() error {
		return uploader.SyncSourceFiles(uctx, build.Files, prevVersion, prevChecksums)
	})

	// Buffered to the number of bundles, so the bundler never blocks on a
	// send even if the uploader has already given up.
	built := make(chan patch.BundleFile, len(build.Previous))
	uploads.Go(func() error {
		return uploader.UploadBundles(uctx, build.Version.ToString(), len(build.Previous), built)
	})

	// ── Patches ─────────────────────────────────────────────────────────────
	log.Section("Patches")

	if err := build.MountPrePatchFiles(); err != nil {
		log.Fatal(err)
	}

	if err := build.CreatePatchFiles(ctx); err != nil {
		log.Fatal(err)
	}
	log.Success("Binary diffs created in %s", log.Elapsed())

	bundler := build.NewBundler()
	bundles, err := bundler.BuildPatchFiles(ctx, func(b patch.BundleFile) { built <- b })
	close(built)
	if err != nil {
		log.Fatal(err)
	}
	log.Success("%d patch bundle(s) built", len(bundles))

	log.Step("Writing manifest")
	if err := manifest.CreateManifestFile(build, bundles); err != nil {
		log.Fatal(err)
	}
	log.Success("Manifest written")

	// ── Upload (finish) ─────────────────────────────────────────────────────
	log.Section("Upload")

	// Everything except the manifest is already in flight or done. Wait for
	// it, and only publish the manifest if all of it landed.
	if err := uploads.Wait(); err != nil {
		log.Fatal(err)
	}

	log.Step("Uploading manifest")
	manifestPath := fmt.Sprintf("%s/%s/%s_manifest.json", configuration.SourceOutputPath(), version.ToString(), version.ToString())
	if err := uploader.UploadManifest(ctx, manifestPath); err != nil {
		log.Fatal(err)
	}

	// ── Done ────────────────────────────────────────────────────────────────
	ui.Stop()
	log.Success("All uploads complete in %s", log.Elapsed())
}
