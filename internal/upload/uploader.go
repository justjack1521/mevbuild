package upload

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"golang.org/x/sync/errgroup"

	"github.com/justjack1521/mevbuild/internal/log"
	"github.com/justjack1521/mevbuild/internal/patch"
	"github.com/justjack1521/mevbuild/internal/ui"
)

// Transfer sizing. A release pushes a handful of very large objects — patch
// bundles run to hundreds of megabytes, and the Unity resource files are of
// the same order — so those go up as concurrent multipart transfers rather
// than one long single-stream PUT that restarts from zero on any failure.
const (
	// uploadPartSize is the multipart chunk size. Objects smaller than this
	// are sent as a single PutObject by the manager, so the small files in a
	// source tree cost nothing extra.
	uploadPartSize = 16 * 1024 * 1024
	// uploadPartConcurrency is the number of parts in flight per object. It
	// multiplies against the file level worker pool, so it stays modest.
	uploadPartConcurrency = 4
)

// Uploader handles syncing source files to DigitalOcean Spaces.
type Uploader struct {
	client   *s3.Client
	transfer *manager.Uploader
	bucket   string
	app      string
	version  string
	// workers bounds bandwidth-bound transfers; copiers bounds the
	// latency-bound server-side copies. They run as separate pools so a few
	// thousand cheap copies never queue behind a handful of large uploads.
	workers int
	copiers int
}

func NewUploader(cfg patch.Configuration, version string) (*Uploader, error) {
	s := cfg.Storage
	workers := cfg.UploadWorkers()
	copiers := cfg.CopyWorkers()

	// Everything goes to a single host. The SDK's default transport keeps only
	// ten idle connections per host, so every connection past that is closed
	// after its request and reopened — with a fresh TLS handshake — for the
	// next one. Size the idle pool to the peak concurrency instead, so a
	// connection is opened once and reused for the rest of the run.
	connections := copiers + workers*uploadPartConcurrency
	httpClient := awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		tr.MaxIdleConns = connections
		tr.MaxIdleConnsPerHost = connections
	})

	awsCfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(s.Region),
		config.WithHTTPClient(httpClient),
		config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(s.AccessKey, s.SecretKey, ""),
		),
		// Recent SDKs attach CRC32 checksums to every upload by default, which
		// on a multipart transfer also means a composite checksum at completion.
		// Spaces is S3 compatible but not on that extension, so the checksums
		// are limited to the operations that genuinely require them.
		config.WithRequestChecksumCalculation(aws.RequestChecksumCalculationWhenRequired),
		config.WithEndpointResolverWithOptions(
			aws.EndpointResolverWithOptionsFunc(func(service, region string, options ...interface{}) (aws.Endpoint, error) {
				return aws.Endpoint{
					URL:               s.Endpoint,
					SigningRegion:     s.Region,
					HostnameImmutable: true,
				}, nil
			}),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = true
	})

	// The manager keeps its own checksum setting rather than inheriting the
	// client's, so it is pinned to WhenRequired here as well.
	transfer := manager.NewUploader(client, func(u *manager.Uploader) {
		u.PartSize = uploadPartSize
		u.Concurrency = uploadPartConcurrency
		u.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})

	return &Uploader{
		client:   client,
		transfer: transfer,
		bucket:   s.Bucket,
		app:      cfg.AppName,
		version:  version,
		workers:  workers,
		copiers:  copiers,
	}, nil
}

func (u *Uploader) sourceKey(version, normalPath string) string {
	return fmt.Sprintf("downloads/%s/src/%s/%s", u.app, version, normalPath)
}

// SyncSourceFiles uploads files to the versioned source folder on Spaces.
// Files unchanged from the previous version are server-side copied (no upload
// bandwidth used). New or changed files are uploaded from local disk.
//
// The two kinds of transfer are bounded by different things — copies by round
// trip latency, uploads by bandwidth — so they run in separate pools at once.
// A failed file does not abort the run: every file is attempted and the
// failures are reported together at the end.
func (u *Uploader) SyncSourceFiles(ctx context.Context, files []*patch.File, prevVersion string, prevChecksums map[string]string) error {
	var target = fmt.Sprintf("downloads/%s/src/%s/", u.app, u.version)

	var copies, uploads []*patch.File
	for _, f := range files {
		if prevVersion != "" && prevChecksums[f.NormalPath] == f.Checksum {
			copies = append(copies, f)
		} else {
			uploads = append(uploads, f)
		}
	}

	phase := ui.Begin("Syncing source files", target, len(files))
	defer phase.End()
	log.Info("%d files to copy from %s, %d to upload", len(copies), prevVersion, len(uploads))

	var uploaded, copied, failed atomic.Int64

	// errgroup.Go blocks once the pool is full, so each pool is fed from its
	// own goroutine or the copies would wait on the uploads being scheduled.
	var pools sync.WaitGroup
	pools.Add(2)

	go func() {
		defer pools.Done()
		group := new(errgroup.Group)
		group.SetLimit(u.copiers)
		for _, f := range copies {
			group.Go(func() error {
				if ctx.Err() != nil {
					return nil
				}
				if err := u.copySourceFile(ctx, f, prevVersion); err != nil {
					failed.Add(1)
					phase.Fail(f.NormalPath, err)
					return nil
				}
				copied.Add(1)
				phase.Advance(f.NormalPath)
				return nil
			})
		}
		_ = group.Wait()
	}()

	go func() {
		defer pools.Done()
		group := new(errgroup.Group)
		group.SetLimit(u.workers)
		for _, f := range uploads {
			group.Go(func() error {
				if ctx.Err() != nil {
					return nil
				}
				if err := u.uploadSourceFile(ctx, f); err != nil {
					failed.Add(1)
					phase.Fail(f.NormalPath, err)
					return nil
				}
				uploaded.Add(1)
				phase.Advance(f.NormalPath)
				return nil
			})
		}
		_ = group.Wait()
	}()

	pools.Wait()

	if err := ctx.Err(); err != nil {
		return err
	}

	if n := failed.Load(); n > 0 {
		log.Error("Sync finished with errors: %d uploaded, %d copied, %d failed", uploaded.Load(), copied.Load(), n)
		return fmt.Errorf("%d files failed to sync", n)
	}

	log.Success("Sync complete: %d uploaded, %d copied", uploaded.Load(), copied.Load())
	return nil
}

// copySourceFile copies f from the previous version's folder into this
// version's, entirely server side.
func (u *Uploader) copySourceFile(ctx context.Context, f *patch.File, prevVersion string) error {
	_, err := u.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     aws.String(u.bucket),
		CopySource: aws.String(u.bucket + "/" + u.sourceKey(prevVersion, f.NormalPath)),
		Key:        aws.String(u.sourceKey(u.version, f.NormalPath)),
		ACL:        types.ObjectCannedACLPublicRead,
	})
	if err != nil {
		return fmt.Errorf("copy: %w", err)
	}
	return nil
}

// uploadSourceFile sends f from local disk. The manager sizes the transfer
// from the file itself, so large source objects go up as concurrent parts and
// small ones still cost a single request.
func (u *Uploader) uploadSourceFile(ctx context.Context, f *patch.File) error {
	fh, err := os.Open(f.LocalPath)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer fh.Close()

	_, err = u.transfer.Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(u.bucket),
		Key:    aws.String(u.sourceKey(u.version, f.NormalPath)),
		Body:   fh,
		ACL:    types.ObjectCannedACLPublicRead,
	})
	if err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	return nil
}

// UploadBundles uploads every patch bundle for target as it arrives on
// bundles, until the channel is closed. It is meant to run alongside the
// bundler so each bundle goes up while the next is still being written;
// expected is the number of bundles the caller intends to send, used to size
// the progress bar. The first failure cancels the remaining uploads.
func (u *Uploader) UploadBundles(ctx context.Context, target string, expected int, bundles <-chan patch.BundleFile) error {
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(u.workers)

	var phase *ui.Phase

receive:
	for {
		select {
		case <-gctx.Done():
			// An upload failed or the build was cancelled. The producer's
			// channel is buffered to capacity, so leaving it unread here does
			// not block the bundler.
			break receive
		case bundle, ok := <-bundles:
			if !ok {
				break receive
			}
			if phase == nil {
				phase = ui.Begin("Uploading bundles", target, expected)
				defer phase.End()
			}
			group.Go(func() error {
				if err := gctx.Err(); err != nil {
					return err
				}
				return u.uploadBundle(gctx, phase, target, bundle.Version.ToString(), bundle.LocalPath)
			})
		}
	}

	return group.Wait()
}

// uploadBundle uploads a patch bundle zip to the CDN.
func (u *Uploader) uploadBundle(ctx context.Context, phase *ui.Phase, target string, version string, localPath string) error {
	key := fmt.Sprintf("downloads/%s/patch/%s/%s_patch.bin", u.app, target, version)

	fh, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("opening bundle %s: %w", localPath, err)
	}
	defer fh.Close()

	stat, err := fh.Stat()
	if err != nil {
		return fmt.Errorf("stating bundle %s: %w", localPath, err)
	}

	_, err = u.transfer.Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(u.bucket),
		Key:    aws.String(key),
		Body:   fh,
		ACL:    types.ObjectCannedACLPublicRead,
	})
	if err != nil {
		return fmt.Errorf("uploading bundle %s: %w", key, err)
	}

	phase.Advance(key)
	log.Success("Uploaded bundle: %s (%s)", key, log.HumanBytes(stat.Size()))
	return nil
}

// UploadManifest uploads the manifest JSON to the CDN.
func (u *Uploader) UploadManifest(ctx context.Context, localPath string) error {
	key := fmt.Sprintf("downloads/%s/manifest/%s_manifest.json", u.app, u.version)

	fh, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("opening manifest %s: %w", localPath, err)
	}
	defer fh.Close()

	_, err = u.transfer.Upload(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(u.bucket),
		Key:         aws.String(key),
		Body:        fh,
		ContentType: aws.String("application/json"),
		ACL:         types.ObjectCannedACLPublicRead,
	})
	if err != nil {
		return fmt.Errorf("uploading manifest %s: %w", key, err)
	}

	log.Success("Uploaded manifest: %s", key)
	return nil
}
