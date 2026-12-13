package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sync"

	"github.com/justjack1521/mevbuild/internal/log"
	"github.com/justjack1521/mevbuild/internal/patch"
	"github.com/justjack1521/mevbuild/internal/ui"
	"github.com/justjack1521/mevbuild/internal/upload"
)

const apkUsage = `mevbuild apk [-dry] [-replace] [-t game] <android build folder>

Uploads a release APK to downloads/android/BlankProject-<version>.apk, where
the website's /download/android link sends players for the promoted version.

The folder is BuildScript's Android output: build.json and the APK it names
(passing the APK itself also works). The upload stops unless build.json says
Android, release profile and release signing, and the APK is the size it
recorded. The version comes from build.json.

An APK already in the bucket with the same SHA-256 is left alone. One with
different content (the version was rebuilt) is only overwritten with -replace.
After uploading, the object is downloaded back from the bucket and its hash
checked, then the public link is checked.

-dry checks the build and the bucket and uploads nothing.
`

func runAPK(args []string) {
	fs := flag.NewFlagSet("apk", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(fs.Output(), apkUsage); fs.PrintDefaults() }
	app := fs.String("t", "game", "application whose config holds the bucket credentials")
	dry := fs.Bool("dry", false, "check the build and the bucket, upload nothing")
	replace := fs.Bool("replace", false, "overwrite an APK of the same version with different content")
	_ = fs.Parse(args)

	if fs.NArg() != 1 {
		fs.Usage()
		os.Exit(2)
	}

	ctx := ui.Start(context.Background())
	defer ui.Stop()

	log.Banner("mevbuild", "android apk")
	log.Section("Build")

	apk, err := upload.LoadAPK(fs.Arg(0))
	if err != nil {
		log.Fatal(err)
	}
	rec := apk.Record
	log.KeyVal("Version", fmt.Sprintf("%s (code %d)", rec.Version, rec.VersionCode))
	log.KeyVal("Patch id", rec.PatchID)
	log.KeyVal("Commit", rec.Commit)
	log.KeyVal("APK", apk.Path)
	log.KeyVal("Size", log.HumanBytes(apk.Size))
	log.KeyVal("SHA-256", apk.SHA256)
	for _, w := range apk.Warnings {
		log.Warn("%s", w)
	}

	log.Section("Bucket")
	configuration, err := patch.NewConfiguration(*app)
	if err != nil {
		log.Fatal(err)
	}
	client, err := upload.NewAssetUploader(configuration)
	if err != nil {
		log.Fatal(err)
	}
	log.KeyVal("Bucket", client.Bucket())
	log.KeyVal("Key", apk.Key)
	log.KeyVal("Public", configuration.Host+"/"+apk.Key)

	remote, err := client.HeadAPK(ctx, apk.Key)
	if err != nil {
		log.Fatal(err)
	}
	switch {
	case remote == nil:
		log.Info("Not in the bucket yet")
	case remote.SHA256 == apk.SHA256 && remote.Size == apk.Size:
		log.Success("Already uploaded (same SHA-256, %s)", remote.LastModified.UTC().Format("2006-01-02 15:04 UTC"))
		checkPublic(ctx, configuration.Host, apk)
		return
	default:
		log.Warn("The bucket holds a different %s: %s, uploaded %s, SHA-256 %q",
			rec.Version, log.HumanBytes(remote.Size), remote.LastModified.UTC().Format("2006-01-02 15:04 UTC"), remote.SHA256)
		if !*replace {
			log.Fatal(fmt.Errorf("not overwriting it without -replace (a rebuild of %s at the same version?)", rec.Version))
		}
		log.Info("-replace: it will be overwritten")
	}

	if *dry {
		log.Success("Dry run: %s would be uploaded to %s", log.HumanBytes(apk.Size), apk.Key)
		return
	}

	log.Section("Upload")
	// Only this command writes under downloads/android/, so an open multipart
	// upload there is one a stopped run left behind; its parts take storage
	// until aborted.
	if n, err := client.AbortLeftovers(ctx, upload.AndroidPrefix); err != nil {
		log.Fatal(err)
	} else if n > 0 {
		log.Info("Aborted %d unfinished upload(s) left by an earlier run", n)
	}
	if err := uploadAPK(ctx, client, apk); err != nil {
		log.Fatal(err)
	}
	log.Success("Uploaded %s", log.HumanBytes(apk.Size))

	log.Step("Downloading it back from the bucket to check it")
	if err := client.VerifyAPK(ctx, apk); err != nil {
		log.Fatal(err)
	}
	log.Success("Bucket copy matches (SHA-256, size, content type)")

	checkPublic(ctx, configuration.Host, apk)
}

// uploadAPK sends the APK with a progress bar counted in MiB.
func uploadAPK(ctx context.Context, client *upload.AssetUploader, apk *upload.APK) error {
	const mib = 1 << 20
	phase := ui.Begin("Uploading APK (MiB)", apk.Key, int((apk.Size+mib-1)/mib))
	defer phase.End()

	var mu sync.Mutex
	shown := int64(0)
	return client.UploadAPK(ctx, apk, func(read int64) {
		mu.Lock()
		defer mu.Unlock()
		for ; shown < (read+mib-1)/mib; shown++ {
			phase.Advance(apk.Key)
		}
	})
}

// checkPublic fails the run if players can't download the APK, and warns if
// the CDN still serves an older copy.
func checkPublic(ctx context.Context, host string, apk *upload.APK) {
	log.Step("Checking the public link")
	pub, err := upload.CheckPublic(ctx, host, apk.Key)
	if err != nil {
		log.Fatal(err)
	}
	if pub.Status != http.StatusOK {
		log.Fatal(fmt.Errorf("%s answers %d", pub.URL, pub.Status))
	}
	if pub.Size != apk.Size {
		log.Warn("%s serves %d bytes, not %d: the CDN still holds an older copy until its cache time runs out (up to an hour)", pub.URL, pub.Size, apk.Size)
		return
	}
	log.Success("%s serves the APK (%s, %s)", pub.URL, log.HumanBytes(pub.Size), pub.ContentType)
}
