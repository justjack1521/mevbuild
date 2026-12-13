package main

import "testing"

func TestShipped(t *testing.T) {
	cases := []struct {
		rel  string
		dir  bool
		want bool
	}{
		{"build.json", false, false},
		{"buildlayout.txt", false, false},
		{"BlankProject_BurstDebugInformation_DoNotShip", true, false},
		{"BlankProject.exe", false, true},
		{"BlankProject_Data", true, true},
		{"BlankProject_Data/StreamingAssets/aa/catalog.json", false, true},
		{"BlankProject_Data/buildlayout.txt", false, true},
	}
	for _, c := range cases {
		if got := shipped(c.rel, c.dir); got != c.want {
			t.Errorf("shipped(%q, %v) = %v, want %v", c.rel, c.dir, got, c.want)
		}
	}
}
