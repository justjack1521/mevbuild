// Package bundlecheck reads built Addressables bundles and finds materials whose
// shader link is empty.
//
// Unity's Scriptable Build Pipeline caches, per asset, everything the asset pulls
// in (Library/BuildCache). If that record leaves out a material's shader, the
// bundle is written with the material's shader as an empty link: no warning at
// build time, and on device the material draws pink with no error either. A
// stale cache did exactly that to 56 materials in November 2026, across several
// builds, so bundles are checked before they go up.
//
// Unity's bundle format is read with the UnityPy Python library (check.py,
// embedded), so this needs Python with UnityPy installed.
package bundlecheck

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

//go:embed check.py
var script []byte

// Broken is a material written with an empty shader link.
type Broken struct {
	Bundle   string `json:"bundle"`
	Material string `json:"material"`
}

// Unreadable is a bundle the checker could not open.
type Unreadable struct {
	Bundle string `json:"bundle"`
	Error  string `json:"error"`
}

// Result is what a check found.
type Result struct {
	Bundles    int // bundles read
	Materials  int // materials checked
	Broken     []Broken
	Unreadable []Unreadable
}

// OK reports whether every bundle was read and no material is broken.
func (r Result) OK() bool { return len(r.Broken) == 0 && len(r.Unreadable) == 0 }

type line struct {
	Broken     *Broken     `json:"broken"`
	Unreadable *Unreadable `json:"unreadable"`
	Done       *struct {
		Bundles   int `json:"bundles"`
		Materials int `json:"materials"`
	} `json:"done"`
	Fatal string `json:"fatal"`
}

// Check reads every bundle in paths with the given Python interpreter.
func Check(ctx context.Context, python string, paths []string) (Result, error) {
	var res Result
	if len(paths) == 0 {
		return res, nil
	}

	dir, err := os.MkdirTemp("", "mevbuild-bundlecheck-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(dir)

	scriptPath := filepath.Join(dir, "check.py")
	if err := os.WriteFile(scriptPath, script, 0o644); err != nil {
		return res, err
	}
	listPath := filepath.Join(dir, "bundles.txt")
	if err := os.WriteFile(listPath, []byte(strings.Join(paths, "\n")+"\n"), 0o644); err != nil {
		return res, err
	}

	// -I: isolated, so nothing from the current directory or user site is imported
	// in place of the standard library.
	cmd := exec.CommandContext(ctx, python, "-I", scriptPath, listPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()

	done := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var l line
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		switch {
		case l.Fatal != "":
			return res, errors.New(l.Fatal)
		case l.Broken != nil:
			res.Broken = append(res.Broken, *l.Broken)
		case l.Unreadable != nil:
			res.Unreadable = append(res.Unreadable, *l.Unreadable)
		case l.Done != nil:
			res.Bundles, res.Materials, done = l.Done.Bundles, l.Done.Materials, true
		}
	}

	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return res, fmt.Errorf("bundle check failed: %w\n%s", err, strings.TrimSpace(stderr.String()))
		}
		return res, fmt.Errorf("running %s: %w (install Python with UnityPy, or pass -python)", python, err)
	}
	if !done {
		return res, fmt.Errorf("bundle check stopped early\n%s", strings.TrimSpace(stderr.String()))
	}
	return res, nil
}
