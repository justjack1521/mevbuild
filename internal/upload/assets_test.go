package upload

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeLayout(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "buildlayout.txt")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadLayout(t *testing.T) {
	path := writeLayout(t, `Summary
	Total Bundle: 3 (0 Scene Bundles, 3 Non-Scene Bundles)
Group Default Local Group (Bundles: 1)
	Archive defaultlocalgroup_assets_all_6325f249886baf2a6b2525ecebe9037c.bundle (Size: 24.72KB, Compression: Lz4HC)
Group ui_card_artwork (Bundles: 2)
	Archive ui_card_artwork_assets_assets/images/ability_cards/adamantiny_2_card_atlas.png_60c334e6c9e84c3c230822ee1d4f4667.bundle (Size: 372.22KB, Compression: Lz4HC)
	Archive ui_card_artwork_assets_assets/images/job_cards/red mage card.png_0123456789abcdef0123456789abcdef.bundle (Size: 1.2MB, Compression: Lz4HC)
`)
	got, err := ReadLayout(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"ui_card_artwork_assets_assets/images/ability_cards/adamantiny_2_card_atlas.png_60c334e6c9e84c3c230822ee1d4f4667.bundle",
		"ui_card_artwork_assets_assets/images/job_cards/red mage card.png_0123456789abcdef0123456789abcdef.bundle",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReadLayoutCountMismatch(t *testing.T) {
	path := writeLayout(t, "Summary\n\tTotal Bundle: 2 (0 Scene Bundles, 2 Non-Scene Bundles)\n\tArchive a_0123456789abcdef0123456789abcdef.bundle (Size: 1KB)\n")
	if _, err := ReadLayout(path); err == nil {
		t.Fatal("expected an error when the archive count does not match the summary")
	}
}

func TestBundleStem(t *testing.T) {
	cases := map[string]string{
		"pc_hunter_assets_all_eedb226c30f8c49653113e33e20e30e2.bundle":                  "pc_hunter_assets_all",
		"scene_app_scenes_scenes/appmain.unity_39e69c4d7ec2b829f11230ade1b70f1b.bundle": "scene_app_scenes_scenes/appmain.unity",
		"ui_card_artwork_assets_assets/x.png_60c334e6c9e84c3c230822ee1d4f4667.bundle":   "ui_card_artwork_assets_assets/x.png",
	}
	for in, want := range cases {
		if got := bundleStem(in); got != want {
			t.Errorf("bundleStem(%q) = %q, want %q", in, got, want)
		}
	}
}
