package patch

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"

	probing "github.com/prometheus-community/pro-bing"
	"gopkg.in/yaml.v3"
)

var (
	errFailedBuildConfiguration = func(err error) error {
		return fmt.Errorf("failed to build configuration: %w", err)
	}
	errConfigFilePathNotSet  = errors.New("config file path not set")
	errFailedParseConfigFile = func(err error) error {
		return fmt.Errorf("failed to parse config file: %w", err)
	}
)

type Configuration struct {
	AppName string               `yaml:"app_name"`
	Host    string               `yaml:"host"`
	Source  string               `yaml:"source"`
	Suffix  string               `yaml:"suffix"`
	Differ  DifferConfiguration  `yaml:"differ"`
	Storage StorageConfiguration `yaml:"storage"`
}

type DifferConfiguration struct {
	VerboseLevel int `yaml:"verbose_level"`
	Timeout      int `yaml:"timeout"`
	Workers      int `yaml:"workers"`
	// Threads is passed to hdiffz -p. hdiffz defaults to 4 threads per process,
	// which multiplies against Workers; keep it at 1 unless Workers is also low.
	Threads int `yaml:"threads"`
	// StreamThresholdMB is the input size at which hdiffz switches from -m
	// (whole file in memory) to -s (streamed). Set 0 to always use -m.
	StreamThresholdMB int `yaml:"stream_threshold_mb"`
}

type StorageConfiguration struct {
	Bucket    string `yaml:"bucket"`
	Region    string `yaml:"region"`
	Endpoint  string `yaml:"endpoint"`
	AccessKey string `yaml:"access_key"`
	SecretKey string `yaml:"secret_key"`
	// Workers is the number of concurrent uploads. These are bandwidth bound.
	Workers int `yaml:"workers"`
	// CopyWorkers is the number of concurrent server-side copies. A copy moves
	// no bytes over the wire — it is one round trip per file — so it wants far
	// more concurrency than an upload.
	CopyWorkers int `yaml:"copy_workers"`
}

// Concurrency defaults. Diffing spawns one hdiffz process per unit of work and
// is CPU bound; hashing is disk bound and stops scaling well before then;
// uploads are bandwidth bound and want more workers than the machine has
// cores; server-side copies are pure latency and want more still.
const (
	defaultUploadWorkers = 8
	defaultCopyWorkers   = 32
	maxHashWorkers       = 8
	// hdiffz runs -p-4 by default, so the real thread count is workers*threads.
	// Pinning threads to 1 keeps that product equal to the worker count.
	defaultDifferThreads = 1
	// -m mode needs newSize+oldSize*5 bytes of RAM per process. Past this size
	// that overwhelms the machine long before the CPU is the limit.
	defaultStreamThresholdMB = 256
)

// DifferWorkers is the number of concurrent hdiffz processes to run. The
// default leaves half the cores free: each process is itself CPU saturating,
// and one per core starves the OS badly enough that hdiffz starts dying.
func (c Configuration) DifferWorkers() int {
	if c.Differ.Workers > 0 {
		return c.Differ.Workers
	}
	if n := runtime.NumCPU() / 2; n > 1 {
		return n
	}
	return 1
}

// DifferThreads is the thread count handed to each hdiffz process.
func (c Configuration) DifferThreads() int {
	if c.Differ.Threads > 0 {
		return c.Differ.Threads
	}
	return defaultDifferThreads
}

// DifferStreamThreshold is the file size, in bytes, at which hdiffz switches to
// stream mode. A negative configured value disables the switch entirely.
func (c Configuration) DifferStreamThreshold() int64 {
	if c.Differ.StreamThresholdMB < 0 {
		return 0
	}
	if c.Differ.StreamThresholdMB > 0 {
		return int64(c.Differ.StreamThresholdMB) << 20
	}
	return int64(defaultStreamThresholdMB) << 20
}

// HashWorkers is the number of files to checksum concurrently.
func (c Configuration) HashWorkers() int {
	if c.Differ.Workers > 0 {
		return c.Differ.Workers
	}
	if n := runtime.NumCPU(); n < maxHashWorkers {
		return n
	}
	return maxHashWorkers
}

// UploadWorkers is the number of concurrent transfers to the object store.
func (c Configuration) UploadWorkers() int {
	if c.Storage.Workers > 0 {
		return c.Storage.Workers
	}
	return defaultUploadWorkers
}

// CopyWorkers is the number of concurrent server-side copies to run.
func (c Configuration) CopyWorkers() int {
	if c.Storage.CopyWorkers > 0 {
		return c.Storage.CopyWorkers
	}
	return defaultCopyWorkers
}

func (c Configuration) SourceInputPath() string {
	return filepath.Join(c.Source, c.AppName, "in")
}

func (c Configuration) SourceOutputPath() string {
	return filepath.Join(c.Source, c.AppName, "out")
}

func NewConfiguration(profile string) (Configuration, error) {
	var result Configuration

	var path = os.Getenv("MEVPATCH_CONFIG_PATH")
	if path == "" {
		return Configuration{}, errFailedBuildConfiguration(errConfigFilePathNotSet)
	}

	file, err := os.ReadFile(filepath.Join(path, fmt.Sprintf("%s.yaml", profile)))
	if err != nil {
		return Configuration{}, errFailedBuildConfiguration(err)
	}

	if err := yaml.Unmarshal(file, &result); err != nil {
		return Configuration{}, errFailedBuildConfiguration(errFailedParseConfigFile(err))
	}

	return result, nil

}

var (
	errConfigurationTestFailed = func(err error) error {
		return fmt.Errorf("configuration test failed: %w", err)
	}
	errFailedToVerifySource = func(err error) error {
		return fmt.Errorf("failed to verify source: %w", err)
	}
	errFailedToParseHostURL = func(url string, err error) error {
		return fmt.Errorf("failed to parse host url %s: %w", url, err)
	}
	errFailedToPingHostURL = func(url string, err error) error {
		return fmt.Errorf("failed to ping host url %s: %w", url, err)
	}
)

func (c Configuration) Test() error {

	_, err := os.Stat(c.Source)
	if err != nil {
		return errConfigurationTestFailed(errFailedToVerifySource(err))
	}

	host, err := url.Parse(c.Host)
	if err != nil {
		return errConfigurationTestFailed(errFailedToParseHostURL(c.Host, err))
	}

	var actual = host.Hostname()

	pinger, err := probing.NewPinger(actual)
	pinger.SetPrivileged(true)
	if err != nil {
		return errConfigurationTestFailed(errFailedToPingHostURL(actual, err))
	}
	pinger.Count = 3
	err = pinger.Run()
	if err != nil {
		return errConfigurationTestFailed(errFailedToPingHostURL(actual, err))
	}

	return nil

}
