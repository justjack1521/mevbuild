package upload

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/justjack1521/mevbuild/internal/log"
	"github.com/justjack1521/mevbuild/internal/patch"
	"github.com/justjack1521/mevbuild/internal/ui"
)

// Remote Addressables bundles live in one shared pool per platform under
// downloads/assets/<platform>/. Their file names end in a hash of the bundle's
// own bytes, so a name already in the bucket holds the same content: uploads
// only ever add, and a release that changes nothing uploads nothing.

// AssetsPrefix is the bucket prefix the game's remote load path reads for platform.
func AssetsPrefix(platform string) string {
	return "downloads/assets/" + platform + "/"
}

// Attempts per bundle before it counts as failed. The SDK retries throttling
// and network errors itself, but not every failure a long multipart transfer
// can hit (Spaces has answered a part with a bare 400), so the whole object is
// tried again after a pause.
const assetAttempts = 4

var (
	// The archive name can hold spaces (Pack Separately bundles are named after
	// the asset's path), so it runs up to the size bracket rather than to the
	// first space.
	layoutArchive = regexp.MustCompile(`^\s*Archive (.+\.bundle) \(Size: `)
	layoutTotal   = regexp.MustCompile(`^\s*Total Bundle: (\d+)`)
)

// ReadLayout returns the remote bundle names an Addressables buildlayout.txt
// lists, as paths relative to ServerData/<platform> with forward slashes.
// The Default Local Group's bundles ship inside the player and are left out.
// It fails if the archive count does not match the layout's own summary, so a
// change in the report's format cannot silently drop bundles.
func ReadLayout(path string) ([]string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("opening build layout: %w", err)
	}
	defer fh.Close()

	var names []string
	total, archives := -1, 0
	scanner := bufio.NewScanner(fh)
	scanner.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if total < 0 {
			if m := layoutTotal.FindStringSubmatch(line); m != nil {
				total, _ = strconv.Atoi(m[1])
				continue
			}
		}
		m := layoutArchive.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		archives++
		name := filepath.ToSlash(m[1])
		if strings.HasPrefix(name, "defaultlocalgroup") {
			continue
		}
		names = append(names, name)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading build layout: %w", err)
	}
	if total < 0 {
		return nil, fmt.Errorf("build layout %s has no \"Total Bundle\" summary line", path)
	}
	if archives != total {
		return nil, fmt.Errorf("build layout lists %d archives but its summary says %d bundles", archives, total)
	}
	return names, nil
}

// AssetBundle is one remote bundle of the build being released.
type AssetBundle struct {
	Name      string // path under ServerData/<platform>, forward slashes
	LocalPath string
	Key       string
	Size      int64
}

// AssetPlan compares the build's bundles with what the bucket already holds.
type AssetPlan struct {
	Prefix  string
	Bundles []AssetBundle
	// Upload are the bundles not yet in the bucket, largest first.
	Upload []AssetBundle
	// Changed are the names in Upload whose bundle (the name without its hash)
	// is already in the bucket under another hash: content that changed since
	// an earlier upload. The rest of Upload is new bundles.
	Changed map[string]bool
	// Conflicts are names already in the bucket with a different size. With
	// content-hash names that cannot happen honestly, so nothing is uploaded.
	Conflicts []string
	// Remote is every object under the prefix, by key.
	Remote map[string]int64
}

// AssetUploader uploads remote Addressables bundles to the bucket.
type AssetUploader struct {
	client   *s3.Client
	transfer *manager.Uploader
	bucket   string
	workers  int
}

// http1Client is the HTTP client both uploaders use: HTTP/1.1, one TCP
// connection per request in flight. Over HTTP/2 every transfer shares a single
// connection, and on a long, lossy route one TCP stream is held to a fraction
// of the line by its round trip time; separate connections each get their own
// window. On the Optus route to sfo3 that was about 0.25 MB/s against
// 0.6-0.75 MB/s. connections sizes the idle pool, so each connection is opened
// once and reused rather than re-handshaken per request.
func http1Client(connections int) *awshttp.BuildableClient {
	return awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		tr.ForceAttemptHTTP2 = false
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		// The SDK's TLS config still offers h2 in ALPN; the server then picks
		// it and drops a client that speaks HTTP/1.1. Offer only http/1.1.
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{}
		} else {
			tr.TLSClientConfig = tr.TLSClientConfig.Clone()
		}
		tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
		tr.MaxIdleConns = connections
		tr.MaxIdleConnsPerHost = connections
	})
}

// NewAssetUploader builds the bundle uploader's client (see http1Client).
func NewAssetUploader(cfg patch.Configuration) (*AssetUploader, error) {
	s := cfg.Storage
	workers := cfg.UploadWorkers()
	connections := workers * uploadPartConcurrency

	httpClient := http1Client(connections)

	awsCfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(s.Region),
		config.WithHTTPClient(httpClient),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(s.AccessKey, s.SecretKey, "")),
		// As NewUploader: Spaces is not on the SDK's default CRC32 extension.
		config.WithRequestChecksumCalculation(aws.RequestChecksumCalculationWhenRequired),
		config.WithEndpointResolverWithOptions(aws.EndpointResolverWithOptionsFunc(
			func(service, region string, options ...interface{}) (aws.Endpoint, error) {
				return aws.Endpoint{URL: s.Endpoint, SigningRegion: s.Region, HostnameImmutable: true}, nil
			})),
	)
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.UsePathStyle = true })
	transfer := manager.NewUploader(client, func(u *manager.Uploader) {
		u.PartSize = uploadPartSize
		u.Concurrency = uploadPartConcurrency
		u.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})

	return &AssetUploader{client: client, transfer: transfer, bucket: s.Bucket, workers: workers}, nil
}

// Bucket is the bucket the uploader writes to.
func (u *AssetUploader) Bucket() string { return u.bucket }

// Plan resolves names against dir (ServerData/<platform>) and the bucket.
// Every name must exist locally: a missing one means the layout belongs to
// another platform or another build, and it fails before anything is sent.
func (u *AssetUploader) Plan(ctx context.Context, names []string, dir, prefix string) (*AssetPlan, error) {
	plan := &AssetPlan{Prefix: prefix, Changed: map[string]bool{}}

	var missing []string
	for _, name := range names {
		local := filepath.Join(dir, filepath.FromSlash(name))
		info, err := os.Stat(local)
		if err != nil {
			missing = append(missing, name)
			continue
		}
		plan.Bundles = append(plan.Bundles, AssetBundle{Name: name, LocalPath: local, Key: prefix + name, Size: info.Size()})
	}
	if len(missing) > 0 {
		shown := missing
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return nil, fmt.Errorf("%d of the layout's %d bundles are not in %s (wrong platform, or a layout from another build?): %s",
			len(missing), len(names), dir, strings.Join(shown, ", "))
	}

	remote, err := u.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	plan.Remote = remote

	remoteStems := map[string]bool{}
	for key := range remote {
		remoteStems[bundleStem(strings.TrimPrefix(key, prefix))] = true
	}

	for _, b := range plan.Bundles {
		size, ok := remote[b.Key]
		switch {
		case ok && size != b.Size:
			plan.Conflicts = append(plan.Conflicts, fmt.Sprintf("%s (bucket %d bytes, local %d)", b.Name, size, b.Size))
		case ok:
		default:
			plan.Upload = append(plan.Upload, b)
			if remoteStems[bundleStem(b.Name)] {
				plan.Changed[b.Name] = true
			}
		}
	}
	sort.Slice(plan.Upload, func(i, j int) bool { return plan.Upload[i].Size > plan.Upload[j].Size })
	return plan, nil
}

// bundleStem is a bundle's name without its trailing _<32 hex>.bundle hash.
var hashSuffix = regexp.MustCompile(`_[0-9a-f]{32}\.bundle$`)

func bundleStem(name string) string { return hashSuffix.ReplaceAllString(name, "") }

// List returns every object under prefix with its size.
func (u *AssetUploader) List(ctx context.Context, prefix string) (map[string]int64, error) {
	out := map[string]int64{}
	pager := s3.NewListObjectsV2Paginator(u.client, &s3.ListObjectsV2Input{Bucket: aws.String(u.bucket), Prefix: aws.String(prefix)})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("listing %s: %w", prefix, err)
		}
		for _, o := range page.Contents {
			out[aws.ToString(o.Key)] = aws.ToInt64(o.Size)
		}
	}
	return out, nil
}

// AbortLeftovers aborts multipart uploads left open under prefix by a stopped
// run; their parts take up storage until aborted. Callers pass a prefix only
// one command writes under, so any open upload there is a leftover.
func (u *AssetUploader) AbortLeftovers(ctx context.Context, prefix string) (int, error) {
	n := 0
	var keyMarker, idMarker *string
	for {
		out, err := u.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{
			Bucket: aws.String(u.bucket), Prefix: aws.String(prefix), KeyMarker: keyMarker, UploadIdMarker: idMarker,
		})
		if err != nil {
			return n, fmt.Errorf("listing open multipart uploads: %w", err)
		}
		for _, mp := range out.Uploads {
			if _, err := u.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
				Bucket: aws.String(u.bucket), Key: mp.Key, UploadId: mp.UploadId,
			}); err != nil {
				return n, fmt.Errorf("aborting multipart upload of %s: %w", aws.ToString(mp.Key), err)
			}
			n++
		}
		if !aws.ToBool(out.IsTruncated) {
			return n, nil
		}
		keyMarker, idMarker = out.NextKeyMarker, out.NextUploadIdMarker
	}
}

// Upload sends every bundle in plan.Upload, retrying each a few times. A failed
// bundle does not stop the others; the failures are returned together.
func (u *AssetUploader) Upload(ctx context.Context, plan *AssetPlan) error {
	phase := ui.Begin("Uploading bundles", plan.Prefix, len(plan.Upload))
	defer phase.End()

	var failed atomic.Int64
	jobs := make(chan AssetBundle)
	var wg sync.WaitGroup
	for i := 0; i < u.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range jobs {
				if err := u.uploadWithRetry(ctx, b); err != nil {
					failed.Add(1)
					phase.Fail(b.Name, err)
					continue
				}
				phase.Advance(b.Name)
			}
		}()
	}
	for _, b := range plan.Upload {
		if ctx.Err() != nil {
			break
		}
		jobs <- b
	}
	close(jobs)
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return err
	}
	if n := failed.Load(); n > 0 {
		return fmt.Errorf("%d of %d bundles failed to upload; rerun to retry them (uploaded ones are skipped)", n, len(plan.Upload))
	}
	return nil
}

func (u *AssetUploader) uploadWithRetry(ctx context.Context, b AssetBundle) error {
	var err error
	for attempt := 1; attempt <= assetAttempts; attempt++ {
		if err = u.uploadOne(ctx, b); err == nil {
			return nil
		}
		if ctx.Err() != nil || attempt == assetAttempts {
			break
		}
		log.Warn("%s: attempt %d of %d failed, retrying: %v", b.Name, attempt, assetAttempts, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt*attempt) * 2 * time.Second):
		}
	}
	return err
}

func (u *AssetUploader) uploadOne(ctx context.Context, b AssetBundle) error {
	fh, err := os.Open(b.LocalPath)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer fh.Close()

	// The manager aborts the multipart upload itself when a part fails.
	_, err = u.transfer.Upload(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(u.bucket),
		Key:         aws.String(b.Key),
		Body:        fh,
		ACL:         types.ObjectCannedACLPublicRead,
		ContentType: aws.String("application/octet-stream"),
	})
	return err
}

// Verify lists the prefix again and checks every bundle of the build is there
// at its local size, so a run only reports success when the catalog can load
// everything it names.
func (u *AssetUploader) Verify(ctx context.Context, plan *AssetPlan) error {
	remote, err := u.List(ctx, plan.Prefix)
	if err != nil {
		return err
	}
	var bad []string
	for _, b := range plan.Bundles {
		size, ok := remote[b.Key]
		switch {
		case !ok:
			bad = append(bad, b.Name+" (missing)")
		case size != b.Size:
			bad = append(bad, fmt.Sprintf("%s (bucket %d bytes, local %d)", b.Name, size, b.Size))
		}
	}
	if len(bad) > 0 {
		shown := bad
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return fmt.Errorf("%d of %d bundles are not in the bucket as built: %s", len(bad), len(plan.Bundles), strings.Join(shown, ", "))
	}
	return nil
}
