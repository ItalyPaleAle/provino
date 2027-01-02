package imaging

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/davidbyttow/govips/v2/vips"
)

var (
	// ErrInvalidRequest marks a request the encoder can't ever satisfy, such as one asking for an unsupported format
	// Callers use it to tell apart the failures that are worth retrying from the ones that aren't
	ErrInvalidRequest = errors.New("invalid variant request")

	// ErrSourceUnreadable marks a source image libvips can't decode, which doesn't change if the same request is attempted again
	ErrSourceUnreadable = errors.New("source image cannot be read")

	errEmptyResolution = fmt.Errorf("%w: resolution is empty", ErrInvalidRequest)
)

// Bound used for the axis of a resolution that was left unconstrained
// libvips picks the scale factor from whichever axis binds first, so a very large bound on one axis makes the other one decide the size
const unconstrainedDimension = 1 << 20

// Number of threads libvips uses within a single operation
//
// Variants are encoded in parallel, one goroutine each, so parallelism belongs between operations rather than inside them: giving each operation its own thread pool would multiply the two and oversubscribe the CPU
// The number of variants encoded at the same time is what the operator tunes instead, with "images.maxConcurrentEncodes"
const vipsConcurrency = 1

// Loader options added to the path of the source when generating a variant, in the syntax libvips reads after a file name
//
// When libvips fails to make a thumbnail from a file, govips reads the whole file into the Go heap and tries again from there, which costs memory and CPU and fails the same way
// It looks for the file under the exact name it was given, so with the options in the name it finds none and returns the first error
// Sequential access is what the thumbnail operation already asks for, so the option changes nothing else
const thumbnailSourceOptions = "[access=sequential]"

var startupOnce sync.Once

// Options contains the process-wide settings for libvips
type Options struct {
	// Logger that receives the libvips diagnostic messages
	Logger *slog.Logger
}

// Startup initializes libvips
// It must be called once before any variant is generated, and repeated calls are ignored
// libvips is never shut down: the process releases what it holds when it exits, and a shutdown could pull it from under an encode that's still running
func Startup(ctx context.Context, opts Options) error {
	var err error
	startupOnce.Do(func() {
		// Route the libvips diagnostics through slog, so they land in the same place as the rest of the application's logs
		logger := opts.Logger
		if logger == nil {
			logger = slog.Default()
		}
		vips.LoggingSettings(func(domain string, level vips.LogLevel, msg string) {
			logger.Log(ctx, vipsLogLevel(level), msg, slog.String("domain", domain))
		}, vips.LogLevelWarning)

		// The operation cache is off, because nothing is repeated: every variant is a new thumbnail of its source, so a cache would only hold memory
		// It also means a source loaded by its path is always read again, never served from a cache of an earlier file at that path
		err = vips.Startup(&vips.Config{
			ConcurrencyLevel: vipsConcurrency,
			MaxCacheSize:     0,
			MaxCacheMem:      0,
		})
		if err != nil {
			return
		}

		// libvips picks a loader from the file's content, which an uploader controls, so a file made to pass for an accepted format could otherwise reach any loader it was built with
		// Some of those aren't safe with untrusted files: an SVG, for example, can embed the other images in its folder, which in the source cache belong to other tenants
		// Blocking them all and allowing the ones provino needs also covers the loaders a later version of libvips adds
		vips.SetOperationBlocked("VipsForeignLoad", true)
		vips.SetOperationBlocked("VipsForeignLoadJpeg", false)
		vips.SetOperationBlocked("VipsForeignLoadPng", false)
		vips.SetOperationBlocked("VipsForeignLoadWebp", false)
		// AVIF, HEIC and HEIF share this one
		vips.SetOperationBlocked("VipsForeignLoadHeif", false)
	})
	if err != nil {
		return fmt.Errorf("failed to initialize libvips: %w", err)
	}

	return nil
}

// Encoder generates variants with libvips
type Encoder struct {
	// Maximum number of pixels in a source image the encoder decodes
	maxSourcePixels int64
}

// NewEncoder returns a new Encoder, which refuses to generate variants of a source with more than maxSourcePixels pixels
// Startup must have been called before the encoder generates anything
func NewEncoder(maxSourcePixels int64) *Encoder {
	return &Encoder{
		maxSourcePixels: maxSourcePixels,
	}
}

// Request describes a single variant to generate
type Request struct {
	// Path of the source image to generate the variant from, which is always a local file: the upload's own copy, or the source cache's
	// libvips reads it directly, so the source never has to sit in the Go heap next to its decoded pixels
	Source string
	// Format the variant is encoded to
	Format Format
	// Quality for lossy formats, between 1 and 100; ignored by the formats that are lossless
	Quality int
	// CPU effort for AVIF and WebP encoding
	Effort int
	// Target resolution
	Resolution Resolution
	// How the source image is mapped onto the target resolution
	Fit Fit
}

// Result describes a variant that was generated
type Result struct {
	// Encoded variant, which the caller writes to the store
	Data []byte
	// Actual width of the variant, which can be smaller than the requested one when fitting inside the requested box, or when the source is smaller than the box
	Width int
	// Actual height of the variant
	Height int
	// Size of the encoded variant, in bytes
	Size int64
}

// Generate creates a single variant and returns it encoded
// The variant is never larger than the source: a box the source can't fill gets the source's own pixels instead
func (e *Encoder) Generate(ctx context.Context, req Request) (Result, error) {
	err := req.validate()
	if err != nil {
		return Result{}, err
	}

	// A caller that already gave up should not start a CPU-intensive encoding operation
	err = ctx.Err()
	if err != nil {
		//nolint:wrapcheck
		return Result{}, err
	}

	// The pixel limit is checked on the file itself before anything decodes it, because an original can reach the store without going through an upload
	// Decoding one that's too large can get the process killed, and the job would then do the same to the next host that retries it
	source, err := e.SourceSize(ctx, req.Source)
	if err != nil {
		return Result{}, err
	}
	err = e.CheckSourceSize(source)
	if err != nil {
		return Result{}, err
	}

	// A cover box the source can't fill gets the largest crop of the box's shape the source holds, which libvips doesn't compute on its own
	// Shrinking only, libvips would keep the source's size on the short side and crop the other to the box, which changes the shape
	if req.Fit == FitCover {
		full, isFull := FullResolution(source, req.Resolution, req.Fit)
		if isFull {
			req.Resolution = full
		}
	}

	// libvips shrinks the image while decoding it, so this never materializes the full-size image when the source is much larger than the variant
	// Shrinking only is what keeps a variant from ever being larger than its source: a contain box the source fits in keeps the source's own size
	width, height, crop := req.thumbnailParams()
	img, err := vips.NewThumbnailWithSizeFromFile(req.Source+thumbnailSourceOptions, width, height, crop, vips.SizeDown)
	if err != nil {
		// The source image never changes once it's uploaded, so a load failure is permanent rather than something to retry
		return Result{}, fmt.Errorf("failed to generate variant: %w: %s", ErrSourceUnreadable, vipsMessage(err))
	}
	defer img.Close()

	buf, err := e.export(img, req)
	if err != nil {
		return Result{}, err
	}

	return Result{
		Data:   buf,
		Width:  img.Width(),
		Height: img.Height(),
		Size:   int64(len(buf)),
	}, nil
}

// SourceSize returns the size of a source image the way its variants see it, after its EXIF orientation is applied
func (e *Encoder) SourceSize(ctx context.Context, source string) (Resolution, error) {
	if source == "" {
		return Resolution{}, fmt.Errorf("%w: source image is empty", ErrInvalidRequest)
	}
	err := ctx.Err()
	if err != nil {
		//nolint:wrapcheck
		return Resolution{}, err
	}

	// Only the header is read here, because this is what the pixel limit is checked against, so no pixels may be decoded before it returns
	// The thumbnail operation is no use for that: it decodes the whole image into memory to turn one whose orientation asks for it
	// The parameters are built from scratch because the defaults reject files with minor damage, which the encoder accepts
	params := &vips.ImportParams{}
	params.Access.Set(vips.AccessSequential)
	header, err := vips.LoadImageFromFileDirect(source, params)
	if err != nil {
		return Resolution{}, fmt.Errorf("failed to read the size of the source image: %w: %s", ErrSourceUnreadable, vipsMessage(err))
	}
	defer header.Close()

	// The stored size is the one before the orientation is applied, so a quarter turn swaps the sides
	size := Resolution{
		Width:  header.Width(),
		Height: header.Height(),
	}
	if swapsSides(header.Orientation()) {
		size.Width, size.Height = size.Height, size.Width
	}
	return size, nil
}

// CheckSourceSize returns an error when a source of this size has more pixels than the encoder decodes
// The error is an ErrSourceUnreadable, because the same source is refused every time
func (e *Encoder) CheckSourceSize(size Resolution) error {
	// Dividing the limit instead of multiplying the sides can't overflow, whatever size a stored manifest claims
	if size.Width > 0 && size.Height > 0 && int64(size.Width) > e.maxSourcePixels/int64(size.Height) {
		return fmt.Errorf("%w: its size of %dx%d is over the limit of %d pixels", ErrSourceUnreadable, size.Width, size.Height, e.maxSourcePixels)
	}
	return nil
}

// Report whether an EXIF orientation turns the image by a quarter, which the last four of its eight values do
func swapsSides(orientation int) bool {
	return orientation >= 5 && orientation <= 8
}

// Encode the resized image in the requested format
func (e *Encoder) export(img *vips.ImageRef, req Request) ([]byte, error) {
	var (
		buf []byte
		err error
	)
	switch req.Format {
	case FormatWebP:
		params := vips.NewWebpExportParams()
		params.Quality = req.Quality
		params.ReductionEffort = req.Effort
		params.StripMetadata = true
		buf, _, err = img.ExportWebp(params)
	case FormatAVIF:
		params := vips.NewAvifExportParams()
		params.Quality = req.Quality
		params.Effort = req.Effort
		params.StripMetadata = true
		buf, _, err = img.ExportAvif(params)
	case FormatJPEG:
		params := vips.NewJpegExportParams()
		params.Quality = req.Quality
		params.StripMetadata = true
		buf, _, err = img.ExportJpeg(params)
	case FormatPNG:
		// PNG is lossless, so the requested quality doesn't apply here
		params := vips.NewPngExportParams()
		params.StripMetadata = true
		buf, _, err = img.ExportPng(params)
	default:
		return nil, fmt.Errorf("%w: unsupported image format '%s'", ErrInvalidRequest, req.Format)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to encode variant as %s: %s", req.Format, vipsMessage(err))
	}

	return buf, nil
}

// Return what libvips said about a failure, without the Go stack trace govips adds to every error
// The trace only shows provino's own calls, and it would end up in the log and in the job's stored state each time
func vipsMessage(err error) string {
	message, _, _ := strings.Cut(err.Error(), "\nStack:\n")
	return strings.TrimSpace(message)
}

// Validate the request, catching the combinations libvips would either reject or silently reinterpret
func (r Request) validate() error {
	switch {
	case r.Source == "":
		return fmt.Errorf("%w: source image is empty", ErrInvalidRequest)
	case r.Resolution.Width <= 0 && r.Resolution.Height <= 0:
		return errEmptyResolution
	case r.Fit == FitCover && (r.Resolution.Width <= 0 || r.Resolution.Height <= 0):
		return fmt.Errorf("%w: fit mode 'cover' requires both a width and a height", ErrInvalidRequest)
	case r.Format.SupportsQuality() && (r.Quality < 1 || r.Quality > 100):
		// Lossy formats carry their own quality in the request, and there's no default to fall back on
		return fmt.Errorf("%w: quality must be between 1 and 100 for format '%s'", ErrInvalidRequest, r.Format)
	case r.Format.SupportsEffort():
		err := r.Format.ValidateEffort(r.Effort)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
		return nil
	case r.Effort != 0:
		return fmt.Errorf("%w: format '%s' does not support effort", ErrInvalidRequest, r.Format)
	default:
		return nil
	}
}

// Translate the request's resolution and fit mode into the arguments of the libvips thumbnail operation
func (r Request) thumbnailParams() (width int, height int, crop vips.Interesting) {
	width = r.Resolution.Width
	height = r.Resolution.Height
	if width <= 0 {
		width = unconstrainedDimension
	}
	if height <= 0 {
		height = unconstrainedDimension
	}

	// "cover" crops the overflow around the center, while "contain" only ever scales
	crop = vips.InterestingNone
	if r.Fit == FitCover {
		crop = vips.InterestingCentre
	}

	return width, height, crop
}

// Map a libvips log level to the equivalent slog one
func vipsLogLevel(level vips.LogLevel) slog.Level {
	switch level {
	case vips.LogLevelError, vips.LogLevelCritical:
		return slog.LevelError
	case vips.LogLevelWarning:
		return slog.LevelWarn
	case vips.LogLevelMessage, vips.LogLevelInfo:
		return slog.LevelInfo
	default:
		return slog.LevelDebug
	}
}
