package fastzip

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"

	"github.com/klauspost/compress/zstd"
	"github.com/saracen/fastzip"
	"github.com/sirupsen/logrus"

	"gitlab.com/gitlab-org/gitlab-runner/commands/helpers/archive"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
)

var flateLevels = map[archive.CompressionLevel]int{
	archive.FastestCompression: 0,
	archive.FastCompression:    1,
	archive.DefaultCompression: 5,
	archive.SlowCompression:    7,
	archive.SlowestCompression: 9,
}

var zstdLevels = map[archive.CompressionLevel]int{
	archive.FastestCompression: 0,
	archive.FastCompression:    int(zstd.SpeedFastest),
	archive.DefaultCompression: int(zstd.SpeedDefault),
	archive.SlowCompression:    int(zstd.SpeedBetterCompression),
	archive.SlowestCompression: int(zstd.SpeedBestCompression),
}

func init() {
	archive.Register(archive.ZipZstd, NewZstdArchiver, nil)
}

const (
	archiverConcurrency = "FASTZIP_ARCHIVER_CONCURRENCY"
	archiverBufferSize  = "FASTZIP_ARCHIVER_BUFFER_SIZE"

	archiverStagingDir = "ARCHIVER_STAGING_DIR" // no prefix: use ArtifactsDownloaderCommand's env setting
)

// archiver is a zip stream archiver.
type archiver struct {
	w     io.Writer
	dir   string
	level archive.CompressionLevel
	zstd  bool
}

// NewArchiver returns a new Zip Archiver.
func NewArchiver(w io.Writer, dir string, level archive.CompressionLevel) (archive.Archiver, error) {
	return &archiver{
		w:     w,
		dir:   dir,
		level: level,
	}, nil
}

// NewArchiver returns a new Zip Archiver (with zstd compression).
func NewZstdArchiver(w io.Writer, dir string, level archive.CompressionLevel) (archive.Archiver, error) {
	return &archiver{
		w:     w,
		dir:   dir,
		level: level,
		zstd:  true,
	}, nil
}

// Archive archives all files provided.
func (a *archiver) Archive(ctx context.Context, files map[string]os.FileInfo) error {
	tmpDir, err := os.MkdirTemp(os.Getenv(archiverStagingDir), "fastzip")
	if err != nil {
		return fmt.Errorf("fastzip archiver unable to create temporary directory: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	opts, err := getArchiverOptionsFromEnvironment(a.w)
	if err != nil {
		return err
	}

	opts = append(opts, fastzip.WithStageDirectory(tmpDir))
	if a.level == archive.FastestCompression {
		opts = append(opts, fastzip.WithArchiverMethod(zip.Store))
	}

	if a.zstd {
		opts = append(opts, fastzip.WithArchiverMethod(zstd.ZipMethodWinZip))
	}

	fa, err := fastzip.NewArchiver(a.w, a.dir, opts...)
	if err != nil {
		return err
	}

	if a.level != archive.FastestCompression {
		if a.zstd {
			fa.RegisterCompressor(zstd.ZipMethodWinZip, fastzip.ZstdCompressor(zstdLevels[a.level]))
		} else {
			fa.RegisterCompressor(zip.Deflate, fastzip.FlateCompressor(flateLevels[a.level]))
		}
	}

	err = fa.Archive(ctx, files)

	if cerr := fa.Close(); err == nil && cerr != nil {
		return cerr
	}

	return err
}

func getArchiverOptionsFromEnvironment(w io.Writer) ([]fastzip.ArchiverOption, error) {
	concurrency, err := getArchiverConcurrencyFromEnvironment(w)
	if err != nil {
		return nil, err
	}

	opts := []fastzip.ArchiverOption{fastzip.WithArchiverConcurrency(concurrency)}

	if val := os.Getenv(archiverBufferSize); val != "" {
		bufferSize, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("fastzip archiver buffer size: %w", err)
		}

		opts = append(opts, fastzip.WithArchiverBufferSize(int(bufferSize)))
	}

	if featureflags.IsOnFromEnv(logrus.StandardLogger(), featureflags.UseFastzipStableFileOrder) {
		opts = append(opts, fastzip.WithStableFileOrder())
	}

	return opts, nil
}

func getArchiverConcurrencyFromEnvironment(w io.Writer) (int, error) {
	val := os.Getenv(archiverConcurrency)
	if val == "" {
		return defaultArchiverConcurrency(w), nil
	}

	concurrency, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("fastzip archiver concurrency: %w", err)
	}

	return int(concurrency), nil
}

// defaultArchiverConcurrency keeps fastzip's per-CPU default only for regular
// files. Above 1, fastzip stages each file before writing it, so a streamed
// output, such as the artifact upload, stalls while a large file compresses.
func defaultArchiverConcurrency(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() {
			return runtime.GOMAXPROCS(0)
		}
	}

	return 1
}
