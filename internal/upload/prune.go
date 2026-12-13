package upload

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Bundles are add-only (see AssetsPrefix), so the pool grows with every
// release. Pruning deletes the bundles no player still loads: everything under
// the platform's prefix that the catalogs of the patches still allowed in don't
// list.

// ReadKeep returns the remote bundle names one keep source lists for platform,
// as names under AssetsPrefix(platform). A source is any of:
//   - an Addressables buildlayout.txt (ReadLayout);
//   - a content catalog (catalog_*.json) from a built player;
//   - an APK, whose assets/aa/<platform>/catalog_*.json is read.
//
// A source that lists no remote bundle for platform is an error: it belongs to
// another platform or isn't a release build, and using it would keep nothing.
func ReadKeep(source, platform string) ([]string, error) {
	var names []string
	var err error
	switch strings.ToLower(filepath.Ext(source)) {
	case ".txt":
		names, err = ReadLayout(source)
	case ".json":
		var data []byte
		if data, err = os.ReadFile(source); err == nil {
			names, err = CatalogBundles(data, platform)
		}
	case ".apk", ".zip":
		names, err = apkCatalogBundles(source, platform)
	default:
		return nil, fmt.Errorf("%s: keep sources are buildlayout.txt, catalog_*.json or .apk", source)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%s lists no remote bundles for %s", source, platform)
	}
	return names, nil
}

// CatalogBundles returns the remote bundles a content catalog loads from the
// platform's pool: the internal ids ending in .bundle that sit under
// /downloads/assets/<platform>/, as names relative to that folder. Local
// bundles (under the player's runtime path) are left out.
func CatalogBundles(catalog []byte, platform string) ([]string, error) {
	var c struct {
		InternalIDs []string `json:"m_InternalIds"`
	}
	if err := json.Unmarshal(catalog, &c); err != nil {
		return nil, fmt.Errorf("reading catalog: %w", err)
	}
	if c.InternalIDs == nil {
		return nil, errors.New("not an Addressables content catalog (no m_InternalIds)")
	}
	marker := "/" + AssetsPrefix(platform)
	seen := map[string]bool{}
	var names []string
	for _, id := range c.InternalIDs {
		id = strings.ReplaceAll(id, `\`, "/")
		if !strings.HasSuffix(id, ".bundle") {
			continue
		}
		i := strings.Index(id, marker)
		if i < 0 {
			continue
		}
		name := id[i+len(marker):]
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names, nil
}

var apkCatalog = regexp.MustCompile(`^assets/aa/([^/]+)/catalog[^/]*\.json$`)

func apkCatalogBundles(apk, platform string) ([]string, error) {
	zr, err := zip.OpenReader(apk)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	var found []*zip.File
	for _, f := range zr.File {
		if m := apkCatalog.FindStringSubmatch(f.Name); m != nil && m[1] == platform {
			found = append(found, f)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("expected one assets/aa/%s/catalog_*.json, found %d", platform, len(found))
	}
	rc, err := found[0].Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	return CatalogBundles(data, platform)
}

// RemoteObject is one object in the bucket.
type RemoteObject struct {
	Key      string
	Size     int64
	Modified time.Time
}

// ListObjects returns every object under prefix with its size and time.
func (u *AssetUploader) ListObjects(ctx context.Context, prefix string) ([]RemoteObject, error) {
	var out []RemoteObject
	pager := s3.NewListObjectsV2Paginator(u.client, &s3.ListObjectsV2Input{Bucket: aws.String(u.bucket), Prefix: aws.String(prefix)})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing %s: %w", prefix, err)
		}
		for _, o := range page.Contents {
			out = append(out, RemoteObject{Key: aws.ToString(o.Key), Size: aws.ToInt64(o.Size), Modified: aws.ToTime(o.LastModified)})
		}
	}
	return out, nil
}

// PrunePlan sorts a platform's pool into what stays and what goes.
type PrunePlan struct {
	Keep    []RemoteObject // listed by a keep source
	Recent  []RemoteObject // listed by none, but newer than the cutoff
	Delete  []RemoteObject // listed by none and older than the cutoff
	Other   []RemoteObject // not a bundle (folder markers and the like): never touched
	Missing []string       // listed by a keep source but not in the bucket
}

// PlanPrune decides, for every object under prefix, whether it is deleted.
// Only .bundle objects directly in the pool are candidates. A bundle modified
// at or after cutoff is kept even if no keep source lists it, so a build being
// uploaded or tested, whose catalog wasn't passed in, survives.
func PlanPrune(objects []RemoteObject, prefix string, keep map[string]bool, cutoff time.Time) PrunePlan {
	var plan PrunePlan
	present := map[string]bool{}
	for _, o := range objects {
		name := strings.TrimPrefix(o.Key, prefix)
		switch {
		case !strings.HasPrefix(o.Key, prefix) || !strings.HasSuffix(name, ".bundle"):
			plan.Other = append(plan.Other, o)
		case keep[name]:
			present[name] = true
			plan.Keep = append(plan.Keep, o)
		case !o.Modified.Before(cutoff):
			plan.Recent = append(plan.Recent, o)
		default:
			plan.Delete = append(plan.Delete, o)
		}
	}
	for name := range keep {
		if !present[name] {
			plan.Missing = append(plan.Missing, name)
		}
	}
	sort.Strings(plan.Missing)
	sort.Slice(plan.Delete, func(i, j int) bool { return plan.Delete[i].Key < plan.Delete[j].Key })
	return plan
}

// Sum is the total size of objects.
func Sum(objects []RemoteObject) int64 {
	var n int64
	for _, o := range objects {
		n += o.Size
	}
	return n
}

// DeleteObjects deletes each object, a few at a time. One request per object
// (not the batch DeleteObjects call, which wants a Content-MD5 the SDK no
// longer sends by default). Failures are collected and returned together;
// done is called after each successful delete.
func (u *AssetUploader) DeleteObjects(ctx context.Context, objects []RemoteObject, done func(RemoteObject)) error {
	jobs := make(chan RemoteObject)
	var (
		mu       sync.Mutex
		failures []error
		wg       sync.WaitGroup
	)
	for i := 0; i < max(u.workers, 1); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for o := range jobs {
				_, err := u.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(u.bucket), Key: aws.String(o.Key)})
				mu.Lock()
				if err != nil {
					failures = append(failures, fmt.Errorf("deleting %s: %w", path.Base(o.Key), err))
				} else if done != nil {
					done(o)
				}
				mu.Unlock()
			}
		}()
	}
	for _, o := range objects {
		select {
		case jobs <- o:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return ctx.Err()
		}
	}
	close(jobs)
	wg.Wait()
	return errors.Join(failures...)
}
