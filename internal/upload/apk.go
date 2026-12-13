package upload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/justjack1521/mevbuild/internal/log"
)

// Android players install the game from one APK per release, served from the
// same bucket as the bundles. The name is fixed by the version alone, so the
// website's /download/android link can build it from the promoted patch's
// version without storing anything on the patch record.

// AndroidPrefix is the bucket prefix the APKs live under.
const AndroidPrefix = "downloads/android/"

// APKKey is the object key of version's APK.
func APKKey(version string) string {
	return AndroidPrefix + "BlankProject-" + version + ".apk"
}

const (
	apkContentType = "application/vnd.android.package-archive"
	// The CDN would otherwise keep an hour-old copy, which only matters when a
	// version is rebuilt and uploaded again with -replace.
	apkCacheControl = "public, max-age=300"
	// apkHashKey is the object metadata holding the APK's SHA-256. A multipart
	// upload's ETag is not a hash of the file, so this is what identifies it.
	apkHashKey = "sha256"
)

var releaseVersion = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// BuildRecord is the build.json BuildScript writes beside the player.
type BuildRecord struct {
	Target          string `json:"target"`
	Version         string `json:"version"`
	VersionCode     int    `json:"versionCode"`
	PatchID         string `json:"patchId"`
	Profile         string `json:"profile"`
	Commit          string `json:"commit"`
	Dirty           bool   `json:"dirty"`
	Signing         string `json:"signing"`
	Player          string `json:"player"`
	PlayerSizeBytes int64  `json:"playerSizeBytes"`
}

// APK is a release APK ready to upload.
type APK struct {
	Record BuildRecord
	Path   string
	Size   int64
	SHA256 string
	Key    string
	// Warnings are things worth showing that don't stop the upload.
	Warnings []string
}

// LoadAPK reads the Android build in dir (BuildScript's output folder, or the
// APK inside it) and checks it is one that may go to players: built for
// Android with the release profile, release-signed, and the APK on disk the
// one build.json describes. It hashes the APK.
func LoadAPK(dir string) (*APK, error) {
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "build.json"))
	if err != nil {
		return nil, fmt.Errorf("reading the build record (pass BuildScript's output folder): %w", err)
	}
	var rec BuildRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", filepath.Join(dir, "build.json"), err)
	}

	switch {
	case rec.Target != "Android":
		return nil, fmt.Errorf("build.json is for %q, not Android", rec.Target)
	case !releaseVersion.MatchString(rec.Version):
		return nil, fmt.Errorf("build.json version %q is not X.Y.Z", rec.Version)
	case rec.Profile != "release":
		return nil, fmt.Errorf("build profile is %q; only release builds go to players", rec.Profile)
	case rec.Signing != "release":
		return nil, fmt.Errorf("APK signing is %q; a debug-signed APK can't update an installed release", rec.Signing)
	case !strings.EqualFold(filepath.Ext(rec.Player), ".apk"):
		return nil, fmt.Errorf("player %q is not an APK (an .aab can't be installed directly)", rec.Player)
	case rec.Player != filepath.Base(rec.Player):
		return nil, fmt.Errorf("build.json player %q is not a file name", rec.Player)
	}

	apk := &APK{Record: rec, Path: filepath.Join(dir, rec.Player), Key: APKKey(rec.Version)}
	info, err := os.Stat(apk.Path)
	if err != nil {
		return nil, fmt.Errorf("the APK build.json names: %w", err)
	}
	apk.Size = info.Size()
	if apk.Size != rec.PlayerSizeBytes {
		return nil, fmt.Errorf("%s is %d bytes but build.json recorded %d: the APK was replaced after the build", rec.Player, apk.Size, rec.PlayerSizeBytes)
	}
	if rec.Dirty {
		apk.Warnings = append(apk.Warnings, "built from a working tree with uncommitted changes (release builds come from a clean clone)")
	}

	if apk.SHA256, err = hashFile(apk.Path); err != nil {
		return nil, err
	}
	return apk, nil
}

func hashFile(p string) (string, error) {
	fh, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	h := sha256.New()
	if _, err := io.Copy(h, fh); err != nil {
		return "", fmt.Errorf("hashing %s: %w", p, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// RemoteAPK is what the bucket holds at an APK's key.
type RemoteAPK struct {
	Size         int64
	SHA256       string // from the object's metadata; empty if it has none
	ContentType  string
	LastModified time.Time
}

// HeadAPK returns the object at key, or nil if there is none.
func (u *AssetUploader) HeadAPK(ctx context.Context, key string) (*RemoteAPK, error) {
	out, err := u.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(u.bucket), Key: aws.String(key)})
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NotFound" || apiErr.ErrorCode() == "NoSuchKey") {
			return nil, nil
		}
		return nil, fmt.Errorf("checking %s: %w", key, err)
	}
	return &RemoteAPK{
		Size:         aws.ToInt64(out.ContentLength),
		SHA256:       out.Metadata[apkHashKey],
		ContentType:  aws.ToString(out.ContentType),
		LastModified: aws.ToTime(out.LastModified),
	}, nil
}

// UploadAPK sends apk to its key, public, as a download with its hash in the
// object's metadata, trying the whole upload again a few times. sent is called
// with the bytes read so far.
func (u *AssetUploader) UploadAPK(ctx context.Context, apk *APK, sent func(int64)) error {
	var err error
	for attempt := 1; attempt <= assetAttempts; attempt++ {
		if err = u.uploadAPKOnce(ctx, apk, sent); err == nil {
			return nil
		}
		if ctx.Err() != nil || attempt == assetAttempts {
			break
		}
		log.Warn("APK upload attempt %d of %d failed, retrying: %v", attempt, assetAttempts, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt*attempt) * 2 * time.Second):
		}
	}
	return err
}

func (u *AssetUploader) uploadAPKOnce(ctx context.Context, apk *APK, sent func(int64)) error {
	fh, err := os.Open(apk.Path)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer fh.Close()

	body := &countingFile{File: fh, total: apk.Size, report: sent}
	_, err = u.transfer.Upload(ctx, &s3.PutObjectInput{
		Bucket:             aws.String(u.bucket),
		Key:                aws.String(apk.Key),
		Body:               body,
		ACL:                types.ObjectCannedACLPublicRead,
		ContentType:        aws.String(apkContentType),
		ContentDisposition: aws.String(fmt.Sprintf("attachment; filename=%q", path.Base(apk.Key))),
		CacheControl:       aws.String(apkCacheControl),
		Metadata: map[string]string{
			apkHashKey: apk.SHA256,
			"version":  apk.Record.Version,
			"commit":   apk.Record.Commit,
			"patch-id": apk.Record.PatchID,
		},
	})
	return err
}

// countingFile reports how much of the file the transfer manager has read. It
// keeps the file's ReadAt and Seek, so the manager still reads parts in
// parallel straight from disk. A retried part is read twice, so the count is
// capped at the file size.
type countingFile struct {
	*os.File
	read   atomic.Int64
	total  int64
	report func(int64)
}

func (c *countingFile) add(n int) {
	if c.report == nil || n <= 0 {
		return
	}
	v := c.read.Add(int64(n))
	if v > c.total {
		v = c.total
	}
	c.report(v)
}

func (c *countingFile) Read(p []byte) (int, error) {
	n, err := c.File.Read(p)
	c.add(n)
	return n, err
}

func (c *countingFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.File.ReadAt(p, off)
	c.add(n)
	return n, err
}

// VerifyAPK downloads the object back from the bucket itself (not the CDN,
// which may hold an older copy) and checks its hash, size, type and metadata.
func (u *AssetUploader) VerifyAPK(ctx context.Context, apk *APK) error {
	out, err := u.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(u.bucket), Key: aws.String(apk.Key)})
	if err != nil {
		return fmt.Errorf("downloading %s back: %w", apk.Key, err)
	}
	defer out.Body.Close()
	h := sha256.New()
	n, err := io.Copy(h, out.Body)
	if err != nil {
		return fmt.Errorf("downloading %s back: %w", apk.Key, err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	switch {
	case n != apk.Size:
		return fmt.Errorf("bucket copy is %d bytes, the APK %d", n, apk.Size)
	case got != apk.SHA256:
		return fmt.Errorf("bucket copy hashes to %s, the APK to %s", got, apk.SHA256)
	case aws.ToString(out.ContentType) != apkContentType:
		return fmt.Errorf("bucket copy has content type %q, not %q", aws.ToString(out.ContentType), apkContentType)
	case out.Metadata[apkHashKey] != apk.SHA256:
		return fmt.Errorf("bucket copy's %s metadata is %q", apkHashKey, out.Metadata[apkHashKey])
	}
	return nil
}

// PublicCheck asks the public host for the APK, as a player's browser would.
// A size other than the APK's usually means the CDN still holds a copy from
// before a -replace; it clears within the object's max-age.
type PublicCheck struct {
	URL         string
	Status      int
	Size        int64
	ContentType string
}

// CheckPublic sends a HEAD for key to host (e.g. https://patch.blankproject.dev).
func CheckPublic(ctx context.Context, host, key string) (*PublicCheck, error) {
	url := strings.TrimSuffix(host, "/") + "/" + key
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("HEAD %s: %w", url, err)
	}
	resp.Body.Close()
	return &PublicCheck{URL: url, Status: resp.StatusCode, Size: resp.ContentLength, ContentType: resp.Header.Get("Content-Type")}, nil
}
