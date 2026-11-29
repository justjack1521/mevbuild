package upload

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	mevmanifest "github.com/justjack1521/mevmanifest/pkg/genproto"
)

// LoadManifestChecksums reads a previously built manifest from local disk and
// returns a map of NormalPath -> Checksum for all files.
func LoadManifestChecksums(outputPath string, version string) (map[string]string, error) {
	path := filepath.Join(outputPath, version, fmt.Sprintf("%s_manifest.json", version))

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // no previous manifest — upload everything
		}
		return nil, fmt.Errorf("reading previous manifest: %w", err)
	}

	var m mevmanifest.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing previous manifest: %w", err)
	}

	result := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		result[f.Path] = f.Checksum
	}
	return result, nil
}
