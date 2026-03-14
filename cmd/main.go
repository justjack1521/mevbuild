package main

import (
	"flag"
	"fmt"
	"github.com/justjack1521/mevbuild/internal/manifest"
	"github.com/justjack1521/mevbuild/internal/patch"
	_ "modernc.org/sqlite"
)

func main() {
	var t string
	var v string
	var r string

	flag.StringVar(&t, "t", "", "target application name")
	flag.StringVar(&v, "v", "", "current patch target version")
	flag.StringVar(&r, "r", "", "rebase version (patches will be built from this version up to target)")
	flag.Parse()

	if t == "" || v == "" || r == "" {
		flag.Usage()
		panic("flags -t, -v and -r are required")
	}

	configuration, err := patch.NewConfiguration(t)
	if err != nil {
		panic(err)
	}

	fmt.Printf("Remote host set as %s\n", configuration.Host)
	fmt.Printf("Source path set as %s\n", configuration.Source)

	if err := configuration.Test(); err != nil {
		panic(err)
	}
	fmt.Println("Configuration test passed successfully")

	version, err := patch.NewVersion(v)
	if err != nil {
		panic(err)
	}

	rebase, err := patch.NewVersion(r)
	if err != nil {
		panic(err)
	}

	// Fetch all released versions from the remote API.
	fmt.Printf("Fetching released versions for %s...\n", t)
	released, err := patch.FetchReleasedVersions(t)
	if err != nil {
		panic(err)
	}
	fmt.Printf("%d released versions found\n", len(released))

	// Filter to versions between rebase and target.
	previous := patch.VersionsBetween(released, rebase, version)

	fmt.Printf("Current version: %s\n", version.ToString())
	fmt.Printf("Rebase version:  %s\n", rebase.ToString())
	fmt.Printf("New minor version: %v\n", version.IsNewMinorVersion())
	fmt.Printf("Building patches for %d previous versions:\n", len(previous))
	for _, prev := range previous {
		fmt.Printf("  - %s\n", prev.ToString())
	}

	ctx, err := patch.NewContext(configuration, version, rebase, previous)
	if err != nil {
		panic(err)
	}

	fmt.Printf("%d files found in version %s\n", len(ctx.Files), ctx.Version.ToString())

	if err := ctx.MountPrePatchFiles(); err != nil {
		panic(err)
	}

	if err := ctx.CreatePatchFiles(); err != nil {
		panic(err)
	}

	var bundler = ctx.NewBundler()

	bundles, err := bundler.BuildPatchFiles()
	if err != nil {
		panic(err)
	}

	if err := manifest.CreateManifestFile(ctx, bundles); err != nil {
		panic(err)
	}

}
