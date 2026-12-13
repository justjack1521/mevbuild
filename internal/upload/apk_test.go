package upload

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeBuild(t *testing.T, edit func(*BuildRecord), apk []byte) string {
	t.Helper()
	dir := t.TempDir()
	rec := BuildRecord{
		Target: "Android", Version: "1.0.29", VersionCode: 1000029, PatchID: "48dae839",
		Profile: "release", Commit: "e1b7d8a", Signing: "release",
		Player: "BlankProject-1.0.29.apk", PlayerSizeBytes: int64(len(apk)),
	}
	if edit != nil {
		edit(&rec)
	}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(dir, "build.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "BlankProject-1.0.29.apk"), apk, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLoadAPK(t *testing.T) {
	body := []byte("PK\x03\x04 not really an apk")
	sum := sha256.Sum256(body)

	dir := writeBuild(t, nil, body)
	for _, arg := range []string{dir, filepath.Join(dir, "BlankProject-1.0.29.apk")} {
		apk, err := LoadAPK(arg)
		if err != nil {
			t.Fatalf("LoadAPK(%s): %v", arg, err)
		}
		if apk.Key != "downloads/android/BlankProject-1.0.29.apk" {
			t.Errorf("key %q", apk.Key)
		}
		if apk.SHA256 != hex.EncodeToString(sum[:]) || apk.Size != int64(len(body)) {
			t.Errorf("hash %s size %d", apk.SHA256, apk.Size)
		}
		if len(apk.Warnings) != 0 {
			t.Errorf("warnings %v", apk.Warnings)
		}
	}

	dirty := writeBuild(t, func(r *BuildRecord) { r.Dirty = true }, body)
	if apk, err := LoadAPK(dirty); err != nil || len(apk.Warnings) != 1 {
		t.Errorf("dirty build: err %v, warnings %v", err, apk)
	}

	refused := map[string]func(*BuildRecord){
		"Windows":        func(r *BuildRecord) { r.Target = "StandaloneWindows64" },
		"not X.Y.Z":      func(r *BuildRecord) { r.Version = "1.0.29-rc" },
		"perf":           func(r *BuildRecord) { r.Profile = "perf" },
		"debug":          func(r *BuildRecord) { r.Signing = "debug" },
		"aab":            func(r *BuildRecord) { r.Player = "BlankProject-1.0.29.aab" },
		"not a name":     func(r *BuildRecord) { r.Player = "../BlankProject-1.0.29.apk" },
		"size mismatch":  func(r *BuildRecord) { r.PlayerSizeBytes++ },
		"missing player": func(r *BuildRecord) { r.Player = "Other.apk" },
	}
	for name, edit := range refused {
		if _, err := LoadAPK(writeBuild(t, edit, body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	if _, err := LoadAPK(t.TempDir()); err == nil || !strings.Contains(err.Error(), "build record") {
		t.Errorf("no build.json: %v", err)
	}
}

func TestCountingFileCapsAtSize(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	fh, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()

	var last int64
	c := &countingFile{File: fh, total: 100, report: func(n int64) { last = n }}
	buf := make([]byte, 60)
	c.ReadAt(buf, 0)
	c.ReadAt(buf, 40)
	c.ReadAt(buf, 0) // a retried part
	if last != 100 {
		t.Errorf("reported %d, want capped at 100", last)
	}
}
