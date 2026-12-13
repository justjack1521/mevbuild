package upload

import (
	"archive/zip"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"
)

const testCatalog = `{"m_InternalIds":[
 "{UnityEngine.AddressableAssets.Addressables.RuntimePath}\\StandaloneWindows64\\defaultlocalgroup_assets_all.bundle",
 "https://patch.blankproject.dev/downloads/assets/StandaloneWindows64/pc_mage_assets_all_0123.bundle",
 "https://patch.blankproject.dev/downloads/assets/StandaloneWindows64/ui_card_artwork_assets_assets/images/a.png_4567.bundle",
 "https://patch.blankproject.dev/downloads/assets/StandaloneWindows64/pc_mage_assets_all_0123.bundle",
 "Assets/Prefabs/Mage.prefab"
]}`

func TestCatalogBundles(t *testing.T) {
	got, err := CatalogBundles([]byte(testCatalog), "StandaloneWindows64")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"pc_mage_assets_all_0123.bundle", "ui_card_artwork_assets_assets/images/a.png_4567.bundle"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// Another platform's pool: nothing, which ReadKeep turns into an error.
	if got, _ := CatalogBundles([]byte(testCatalog), "Android"); len(got) != 0 {
		t.Errorf("Android from a Windows catalog: %v", got)
	}
	if _, err := CatalogBundles([]byte(`{"x":1}`), "Android"); err == nil {
		t.Error("a JSON file with no m_InternalIds was accepted as a catalog")
	}
}

func TestReadKeepAPK(t *testing.T) {
	dir := t.TempDir()
	apk := filepath.Join(dir, "game.apk")
	f, err := os.Create(apk)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("assets/aa/Android/catalog_2026.12.05.10.26.31.json")
	w.Write([]byte(`{"m_InternalIds":["https://patch.blankproject.dev/downloads/assets/Android/fiend_bomb_assets_all_89ab.bundle"]}`))
	zw.Create("assets/aa/Android/catalog_2026.12.05.10.26.31.hash")
	zw.Close()
	f.Close()

	got, err := ReadKeep(apk, "Android")
	if err != nil || !reflect.DeepEqual(got, []string{"fiend_bomb_assets_all_89ab.bundle"}) {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := ReadKeep(apk, "StandaloneWindows64"); err == nil {
		t.Error("an Android APK was accepted as a Windows keep source")
	}
}

func TestPlanPrune(t *testing.T) {
	const prefix = "downloads/assets/Android/"
	cutoff := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	old := cutoff.Add(-24 * time.Hour)
	objects := []RemoteObject{
		{Key: prefix, Modified: old},                                     // folder marker
		{Key: prefix + "kept_1111.bundle", Size: 1, Modified: old},       // listed
		{Key: prefix + "stale_2222.bundle", Size: 10, Modified: old},     // goes
		{Key: prefix + "fresh_3333.bundle", Size: 100, Modified: cutoff}, // too new to touch
		{Key: prefix + "notes.txt", Modified: old},                       // not a bundle
		{Key: prefix + "ui/art/x.png_4444.bundle", Size: 5, Modified: old},
	}
	keep := map[string]bool{"kept_1111.bundle": true, "ui/art/x.png_4444.bundle": true, "gone_5555.bundle": true}

	plan := PlanPrune(objects, prefix, keep, cutoff)

	keys := func(os []RemoteObject) []string {
		var k []string
		for _, o := range os {
			k = append(k, o.Key)
		}
		sort.Strings(k)
		return k
	}
	if got := keys(plan.Delete); !reflect.DeepEqual(got, []string{prefix + "stale_2222.bundle"}) {
		t.Errorf("delete = %v", got)
	}
	if got := keys(plan.Keep); !reflect.DeepEqual(got, []string{prefix + "kept_1111.bundle", prefix + "ui/art/x.png_4444.bundle"}) {
		t.Errorf("keep = %v", got)
	}
	if got := keys(plan.Recent); !reflect.DeepEqual(got, []string{prefix + "fresh_3333.bundle"}) {
		t.Errorf("recent = %v", got)
	}
	if got := keys(plan.Other); !reflect.DeepEqual(got, []string{prefix, prefix + "notes.txt"}) {
		t.Errorf("other = %v", got)
	}
	if !reflect.DeepEqual(plan.Missing, []string{"gone_5555.bundle"}) {
		t.Errorf("missing = %v", plan.Missing)
	}
}
