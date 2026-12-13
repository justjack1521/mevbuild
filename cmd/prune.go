package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/justjack1521/mevbuild/internal/log"
	"github.com/justjack1521/mevbuild/internal/patch"
	"github.com/justjack1521/mevbuild/internal/ui"
	"github.com/justjack1521/mevbuild/internal/upload"
)

const pruneUsage = `mevbuild prune -platform StandaloneWindows64|Android -keep <source> [-keep <source> ...] [-recent 168h] [-delete]

Deletes the remote Addressables bundles no player still loads from
downloads/assets/<platform>/. Bundle uploads only ever add, so every release
leaves the previous one's changed bundles behind.

Every bundle a -keep source lists stays. Pass one for every patch still
allowed in, and for any build being tested: a buildlayout.txt, a player's
catalog_*.json, or an APK. Bundles uploaded within -recent stay too, so a
build whose source was left out isn't caught mid-upload or mid-test. Only
.bundle objects are ever deleted.

Without -delete it only reports. It stops before deleting anything if a kept
bundle is missing from the bucket (a wrong source, or a broken release), and
after deleting it lists the pool again to check every kept bundle is there.
`

// keepSources collects repeated -keep flags.
type keepSources []string

func (k *keepSources) String() string     { return strings.Join(*k, ", ") }
func (k *keepSources) Set(v string) error { *k = append(*k, v); return nil }

func runPrune(args []string) {
	fs := flag.NewFlagSet("prune", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(fs.Output(), pruneUsage); fs.PrintDefaults() }
	app := fs.String("t", "game", "application whose config holds the bucket credentials")
	platform := fs.String("platform", "", "Addressables build target: StandaloneWindows64 or Android")
	var keeps keepSources
	fs.Var(&keeps, "keep", "build layout, catalog_*.json or APK whose bundles stay (repeatable)")
	recent := fs.Duration("recent", 7*24*time.Hour, "keep bundles uploaded within this long, listed or not")
	del := fs.Bool("delete", false, "delete; without it, only report")
	workers := fs.Int("j", 16, "concurrent deletes")
	_ = fs.Parse(args)

	if !platformName.MatchString(*platform) || len(keeps) == 0 || fs.NArg() > 0 {
		fs.Usage()
		os.Exit(2)
	}
	prefix := upload.AssetsPrefix(*platform)
	cutoff := time.Now().Add(-*recent)

	ctx := ui.Start(context.Background())
	defer ui.Stop()

	log.Banner("mevbuild", "prune addressables bundles")
	log.Section("Configuration")

	configuration, err := patch.NewConfiguration(*app)
	if err != nil {
		log.Fatal(err)
	}
	configuration.Storage.Workers = *workers
	client, err := upload.NewAssetUploader(configuration)
	if err != nil {
		log.Fatal(err)
	}
	log.KeyVal("Bucket", client.Bucket())
	log.KeyVal("Prefix", prefix)
	log.KeyVal("Recent", fmt.Sprintf("uploaded after %s", cutoff.UTC().Format("2006-01-02 15:04 UTC")))

	log.Section("Keep")
	keep := map[string]bool{}
	for i, source := range keeps {
		names, err := upload.ReadKeep(source, *platform)
		if err != nil {
			log.Fatal(err)
		}
		added := 0
		for _, n := range names {
			if !keep[n] {
				keep[n] = true
				added++
			}
		}
		log.KeyVal(fmt.Sprintf("Source %d", i+1), fmt.Sprintf("%d bundles (%d not in an earlier source)", len(names), added))
		log.Detail("%s", source)
	}

	log.Section("Plan")
	objects, err := client.ListObjects(ctx, prefix)
	if err != nil {
		log.Fatal(err)
	}
	plan := upload.PlanPrune(objects, prefix, keep, cutoff)
	log.KeyVal("Under prefix", fmt.Sprintf("%d (%s)", len(objects), log.HumanBytes(upload.Sum(objects))))
	log.KeyVal("Kept, listed", fmt.Sprintf("%d (%s)", len(plan.Keep), log.HumanBytes(upload.Sum(plan.Keep))))
	log.KeyVal("Kept, recent", fmt.Sprintf("%d (%s)", len(plan.Recent), log.HumanBytes(upload.Sum(plan.Recent))))
	log.KeyVal("Not bundles", fmt.Sprint(len(plan.Other)))
	log.KeyVal("To delete", fmt.Sprintf("%d (%s)", len(plan.Delete), log.HumanBytes(upload.Sum(plan.Delete))))
	for _, o := range plan.Recent {
		log.Detail("recent: %s (%s)", strings.TrimPrefix(o.Key, prefix), o.Modified.UTC().Format("2006-01-02 15:04"))
	}

	if len(plan.Missing) > 0 {
		for i, n := range plan.Missing {
			if i == 20 {
				log.Detail("... and %d more", len(plan.Missing)-20)
				break
			}
			log.Error("kept but not in the bucket: %s", n)
		}
		log.Fatal(fmt.Errorf("%d kept bundles are missing from the bucket: a keep source is for another platform or build, or a release is broken; nothing was deleted", len(plan.Missing)))
	}

	if !*del {
		for _, o := range plan.Delete {
			log.Detail("- %s (%s, %s)", strings.TrimPrefix(o.Key, prefix), log.HumanBytes(o.Size), o.Modified.UTC().Format("2006-01-02"))
		}
		log.Success("Dry run: %d bundles, %s would be deleted (run again with -delete)", len(plan.Delete), log.HumanBytes(upload.Sum(plan.Delete)))
		return
	}

	log.Section("Delete")
	if len(plan.Delete) > 0 {
		deleted := 0
		err := client.DeleteObjects(ctx, plan.Delete, func(o upload.RemoteObject) {
			deleted++
			log.Detail("deleted %s", strings.TrimPrefix(o.Key, prefix))
		})
		if err != nil {
			log.Error("%v", err)
			log.Fatal(fmt.Errorf("%d of %d deletes failed; run again to retry", len(plan.Delete)-deleted, len(plan.Delete)))
		}
	} else {
		log.Info("Nothing to delete")
	}

	log.Step("Checking every kept bundle is still in the bucket")
	after, err := client.ListObjects(ctx, prefix)
	if err != nil {
		log.Fatal(err)
	}
	check := upload.PlanPrune(after, prefix, keep, cutoff)
	if len(check.Missing) > 0 {
		log.Fatal(fmt.Errorf("%d kept bundles are no longer in the bucket", len(check.Missing)))
	}
	if len(check.Delete) > 0 {
		log.Warn("%d bundles that should be gone are still listed", len(check.Delete))
	}
	log.Success("Deleted %d bundles (%s); %d kept bundles all present, %d objects left (%s)",
		len(plan.Delete), log.HumanBytes(upload.Sum(plan.Delete)), len(keep), len(after), log.HumanBytes(upload.Sum(after)))
}
