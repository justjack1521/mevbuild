package patch

import (
	"encoding/json"
	"fmt"
	"net/http"
)

const versionsHost = "https://mevius-mevway-9mxlj.ondigitalocean.app"

// FetchReleasedVersions fetches all released versions for an application
// from the remote API, returning them in descending order (newest first).
func FetchReleasedVersions(app string) ([]Version, error) {
	url := fmt.Sprintf("%s/public/patch/versions?application=%s", versionsHost, app)

	resp, err := http.Get(url)
	if err != nil {
		return nil, fmt.Errorf("fetching versions: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d fetching versions", resp.StatusCode)
	}

	var raw []string
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decoding versions response: %w", err)
	}

	versions := make([]Version, 0, len(raw))
	for _, s := range raw {
		v, err := NewVersion(s)
		if err != nil {
			return nil, fmt.Errorf("parsing version %q: %w", s, err)
		}
		versions = append(versions, v)
	}

	return versions, nil
}

// VersionsBetween returns all versions from the released list that fall
// between rebase (inclusive) and target (exclusive).
//
// The returned slice is in ascending order (oldest first), matching the
// order patches need to be applied.
func VersionsBetween(released []Version, rebase Version, target Version) []Version {
	released_set := make(map[string]bool, len(released))
	for _, v := range released {
		released_set[v.ToString()] = true
	}

	var result []Version

	// Include the rebase version itself if it exists.
	if released_set[rebase.ToString()] {
		result = append(result, rebase)
	}

	// Walk from rebase up to (but not including) target.
	current := rebase
	for {
		next := stepForward(current)
		if next.Equal(current) {
			break
		}
		current = next

		if current.Equal(target) {
			break
		}

		if released_set[current.ToString()] {
			result = append(result, current)
		}
	}

	return result
}

// stepForward increments a version by one patch, rolling over minor/major.
func stepForward(v Version) Version {
	v.Patch++
	return v
}
