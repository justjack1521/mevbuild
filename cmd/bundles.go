package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/justjack1521/mevbuild/internal/log"
	"github.com/justjack1521/mevbuild/internal/patch"
	"github.com/justjack1521/mevbuild/internal/ui"
	"github.com/justjack1521/mevbuild/internal/upload"
)

const bundlesUsage = `mevbuild bundles -project <unity project> -platform StandaloneWindows64|Android [-dry] [-t game] [-j N] [-layout <file>]

Uploads the remote Addressables bundles of the project's last Addressables
build to downloads/assets/<platform>/, add-only. The bundle list comes from
Library/com.unity.addressables/buildlayout.txt, so only what that build's
catalog uses goes up, not everything that has piled up in ServerData.
-dry lists what would be uploaded and sends nothing.
`

var platformName = regexp.MustCompile(`^[A-Za-z0-9]+$`)

func runBundles(args []string) {
	fs := flag.NewFlagSet("bundles", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(fs.Output(), bundlesUsage); fs.PrintDefaults() }
	app := fs.String("t", "game", "application whose config holds the bucket credentials")
	project := fs.String("project", "", "Unity project folder the build ran in")
	platform := fs.String("platform", "", "Addressables build target: StandaloneWindows64 or Android")
	layout := fs.String("layout", "", "build layout to read (default <project>/Library/com.unity.addressables/buildlayout.txt)")
	dry := fs.Bool("dry", false, "show what would be uploaded, upload nothing")
	workers := fs.Int("j", 0, "concurrent uploads (0 = from config)")
	_ = fs.Parse(args)

	if *project == "" || !platformName.MatchString(*platform) {
		fs.Usage()
		os.Exit(2)
	}
	if *layout == "" {
		*layout = filepath.Join(*project, "Library", "com.unity.addressables", "buildlayout.txt")
	}
	serverData := filepath.Join(*project, "ServerData", *platform)
	prefix := upload.AssetsPrefix(*platform)

	ctx := ui.Start(context.Background())
	defer ui.Stop()

	log.Banner("mevbuild", "addressables bundles")
	log.Section("Configuration")

	configuration, err := patch.NewConfiguration(*app)
	if err != nil {
		log.Fatal(err)
	}
	if *workers > 0 {
		configuration.Storage.Workers = *workers
	}
	uploader, err := upload.NewAssetUploader(configuration)
	if err != nil {
		log.Fatal(err)
	}

	log.KeyVal("Bucket", uploader.Bucket())
	log.KeyVal("Prefix", prefix)
	log.KeyVal("Layout", *layout)
	log.KeyVal("Bundles from", serverData)
	log.KeyVal("Workers", fmt.Sprint(configuration.UploadWorkers()))

	log.Section("Plan")
	names, err := upload.ReadLayout(*layout)
	if err != nil {
		log.Fatal(err)
	}
	plan, err := uploader.Plan(ctx, names, serverData, prefix)
	if err != nil {
		log.Fatal(err)
	}

	var total, upBytes, changedBytes int64
	for _, b := range plan.Bundles {
		total += b.Size
	}
	changed := 0
	for _, b := range plan.Upload {
		upBytes += b.Size
		if plan.Changed[b.Name] {
			changed++
			changedBytes += b.Size
		}
	}
	log.KeyVal("In catalog", fmt.Sprintf("%d (%s)", len(plan.Bundles), log.HumanBytes(total)))
	log.KeyVal("Uploaded", fmt.Sprintf("%d (%s)", len(plan.Bundles)-len(plan.Upload)-len(plan.Conflicts), log.HumanBytes(total-upBytes)))
	log.KeyVal("New", fmt.Sprintf("%d (%s)", len(plan.Upload)-changed, log.HumanBytes(upBytes-changedBytes)))
	log.KeyVal("Changed", fmt.Sprintf("%d (%s)", changed, log.HumanBytes(changedBytes)))
	log.KeyVal("Under prefix", fmt.Sprint(len(plan.Remote)))
	for _, b := range plan.Upload {
		if plan.Changed[b.Name] {
			log.Detail("~ %s (%s)", b.Name, log.HumanBytes(b.Size))
		}
	}

	if len(plan.Conflicts) > 0 {
		for _, c := range plan.Conflicts {
			log.Error("%s", c)
		}
		log.Fatal(fmt.Errorf("%d bundle names are already in the bucket with different contents; nothing was uploaded", len(plan.Conflicts)))
	}

	if *dry {
		log.Success("Dry run: %d bundles, %s to upload", len(plan.Upload), log.HumanBytes(upBytes))
		return
	}

	log.Section("Upload")
	if len(plan.Upload) > 0 {
		aborted, err := uploader.AbortLeftovers(ctx, prefix)
		if err != nil {
			log.Fatal(err)
		}
		if aborted > 0 {
			log.Info("Aborted %d unfinished multipart uploads left by an earlier run", aborted)
		}
		if err := uploader.Upload(ctx, plan); err != nil {
			log.Fatal(err)
		}
	} else {
		log.Info("Nothing to upload")
	}

	log.Step("Verifying the bucket holds every bundle of this build")
	if err := uploader.Verify(ctx, plan); err != nil {
		log.Fatal(err)
	}
	log.Success("All %d bundles are in the bucket (%s uploaded in %s)", len(plan.Bundles), log.HumanBytes(upBytes), log.Elapsed().Round(1e9))
}
