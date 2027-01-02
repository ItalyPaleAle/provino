package imaging

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Pixel limit of the encoders the tests use, which is the default of "images.maxSourcePixels"
const testMaxSourcePixels = 50_000_000

// Write a source file the way the source cache does, with a name that says nothing about its format, and return its path
func testSourceFile(t *testing.T, data []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "source.orig")
	err := os.WriteFile(path, data, 0o600)
	require.NoError(t, err)
	return path
}

// Generate a PNG to use as the source image of the tests, sized so variants are always a downscale
func testImage(t *testing.T, width int, height int) string {
	t.Helper()

	img, err := vips.Black(width, height)
	require.NoError(t, err)
	defer img.Close()

	buf, _, err := img.ExportPng(vips.NewPngExportParams())
	require.NoError(t, err)

	return testSourceFile(t, buf)
}

func newTestEncoder(t *testing.T) *Encoder {
	t.Helper()

	err := Startup(t.Context(), Options{})
	require.NoError(t, err)

	return NewEncoder(testMaxSourcePixels)
}

func TestEncoderGenerate(t *testing.T) {
	encoder := newTestEncoder(t)
	source := testImage(t, 1600, 1200)

	tests := []struct {
		name       string
		format     Format
		resolution Resolution
		fit        Fit
		wantWidth  int
		wantHeight int
	}{
		{
			name:       "webp contain",
			format:     FormatWebP,
			resolution: Resolution{Width: 400, Height: 400},
			fit:        FitContain,
			// The source is 4:3, so fitting it in a square box makes the height the binding side
			wantWidth:  400,
			wantHeight: 300,
		},
		{
			name:       "avif cover",
			format:     FormatAVIF,
			resolution: Resolution{Width: 200, Height: 200},
			fit:        FitCover,
			wantWidth:  200,
			wantHeight: 200,
		},
		{
			name:       "jpeg width only",
			format:     FormatJPEG,
			resolution: Resolution{Width: 800},
			fit:        FitContain,
			wantWidth:  800,
			wantHeight: 600,
		},
		{
			name:       "png height only",
			format:     FormatPNG,
			resolution: Resolution{Height: 300},
			fit:        FitContain,
			wantWidth:  400,
			wantHeight: 300,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := encoder.Generate(t.Context(), Request{
				Source:     source,
				Format:     tt.format,
				Quality:    60,
				Resolution: tt.resolution,
				Fit:        tt.fit,
			})
			require.NoError(t, err)

			assert.Equal(t, tt.wantWidth, res.Width)
			assert.Equal(t, tt.wantHeight, res.Height)
			assert.Positive(t, res.Size)
			assert.Len(t, res.Data, int(res.Size))

			// The encoded variant must actually be in the requested format, which is what a client relies on when it picks a variant by its extension
			written, err := vips.NewImageFromBuffer(res.Data)
			require.NoError(t, err)
			defer written.Close()
			assert.Equal(t, tt.wantWidth, written.Width())
			assert.Equal(t, tt.wantHeight, written.Height())
		})
	}
}

// Encode a JPEG whose pixels are stored at one size and whose EXIF orientation turns them by a quarter
func testRotatedJPEG(t *testing.T, storedWidth int, storedHeight int) string {
	t.Helper()
	return testOrientedJPEG(t, storedWidth, storedHeight, 6)
}

// Encode a JPEG whose pixels are stored at one size, with the given EXIF orientation
func testOrientedJPEG(t *testing.T, storedWidth int, storedHeight int, orientation int) string {
	t.Helper()

	img, err := vips.Black(storedWidth, storedHeight)
	require.NoError(t, err)
	defer img.Close()
	err = img.ToColorSpace(vips.InterpretationSRGB)
	require.NoError(t, err)
	err = img.SetOrientation(orientation)
	require.NoError(t, err)

	params := vips.NewJpegExportParams()
	params.Quality = 80
	buf, _, err := img.ExportJpeg(params)
	require.NoError(t, err)

	return testSourceFile(t, buf)
}

// A box the source can't fill gets the source's own pixels, so no variant is ever larger than its source
func TestEncoderGenerateNeverEnlarges(t *testing.T) {
	encoder := newTestEncoder(t)
	square := testImage(t, 800, 800)
	landscape := testImage(t, 1200, 800)

	tests := []struct {
		name       string
		source     string
		resolution Resolution
		fit        Fit
		wantWidth  int
		wantHeight int
	}{
		{
			name:       "contain box larger than the source",
			source:     square,
			resolution: Resolution{Width: 1000, Height: 1000},
			fit:        FitContain,
			wantWidth:  800,
			wantHeight: 800,
		},
		{
			name:       "contain width only, wider than the source",
			source:     square,
			resolution: Resolution{Width: 2000},
			fit:        FitContain,
			wantWidth:  800,
			wantHeight: 800,
		},
		{
			// Shrinking only would give 800x500 here, which is a different shape than the box
			name:       "cover box wider than the source keeps the box's shape",
			source:     square,
			resolution: Resolution{Width: 1200, Height: 500},
			fit:        FitCover,
			wantWidth:  800,
			wantHeight: 333,
		},
		{
			name:       "cover box taller than the source keeps the box's shape",
			source:     landscape,
			resolution: Resolution{Width: 900, Height: 1350},
			fit:        FitCover,
			wantWidth:  533,
			wantHeight: 800,
		},
		{
			name:       "cover box the source fills is unchanged",
			source:     landscape,
			resolution: Resolution{Width: 600, Height: 250},
			fit:        FitCover,
			wantWidth:  600,
			wantHeight: 250,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := encoder.Generate(t.Context(), Request{
				Source:     tt.source,
				Format:     FormatWebP,
				Quality:    80,
				Resolution: tt.resolution,
				Fit:        tt.fit,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantWidth, res.Width)
			assert.Equal(t, tt.wantHeight, res.Height)
		})
	}

	// The crop is computed on the source as it's displayed, after its orientation turns it upright
	t.Run("cover box on a rotated source", func(t *testing.T) {
		res, err := encoder.Generate(t.Context(), Request{
			Source:     testRotatedJPEG(t, 800, 600),
			Format:     FormatWebP,
			Quality:    80,
			Resolution: Resolution{Width: 1200, Height: 500},
			Fit:        FitCover,
		})
		require.NoError(t, err)
		assert.Equal(t, 600, res.Width)
		assert.Equal(t, 250, res.Height)
	})
}

func TestEncoderSourceSize(t *testing.T) {
	encoder := newTestEncoder(t)

	t.Run("plain source", func(t *testing.T) {
		size, err := encoder.SourceSize(t.Context(), testImage(t, 640, 480))
		require.NoError(t, err)
		assert.Equal(t, Resolution{Width: 640, Height: 480}, size)
	})

	// Variants apply the EXIF orientation, so the size they see is the upright one
	t.Run("rotated source", func(t *testing.T) {
		size, err := encoder.SourceSize(t.Context(), testRotatedJPEG(t, 800, 600))
		require.NoError(t, err)
		assert.Equal(t, Resolution{Width: 600, Height: 800}, size)
	})

	// The job plans its variants from this size, so it has to be the one a variant that keeps the source's own pixels comes out at
	t.Run("matches the size of a full-size variant in every orientation", func(t *testing.T) {
		for orientation := 1; orientation <= 8; orientation++ {
			source := testOrientedJPEG(t, 80, 60, orientation)
			size, err := encoder.SourceSize(t.Context(), source)
			require.NoError(t, err)

			res, err := encoder.Generate(t.Context(), Request{
				Source:     source,
				Format:     FormatPNG,
				Resolution: Resolution{Width: 1000, Height: 1000},
				Fit:        FitContain,
			})
			require.NoError(t, err)
			assert.Equal(t, Resolution{Width: res.Width, Height: res.Height}, size, "orientation %d", orientation)
		}
	})

	// The pixel limit is checked against this size, so reading it can't cost the memory the limit is there to bound
	t.Run("decodes no pixels of a rotated source", func(t *testing.T) {
		const width, height = 8000, 6000
		source := testRotatedJPEG(t, width, height)

		var before, after vips.MemoryStats
		vips.ReadVipsMemStats(&before)
		size, err := encoder.SourceSize(t.Context(), source)
		require.NoError(t, err)
		vips.ReadVipsMemStats(&after)

		assert.Equal(t, Resolution{Width: height, Height: width}, size)
		assert.Less(t, after.MemHigh-before.MemHigh, int64(width*height*3/10), "the image was decoded to read its size")
	})

	t.Run("empty source", func(t *testing.T) {
		_, err := encoder.SourceSize(t.Context(), "")
		require.ErrorIs(t, err, ErrInvalidRequest)
	})

	t.Run("unreadable source", func(t *testing.T) {
		_, err := encoder.SourceSize(t.Context(), testSourceFile(t, []byte("hello world, this is not an image")))
		require.ErrorIs(t, err, ErrSourceUnreadable)
		// What libvips said is kept for the log, without the stack trace govips adds
		require.ErrorContains(t, err, "not a known file format")
		assert.NotContains(t, err.Error(), "goroutine")
	})

	t.Run("missing source", func(t *testing.T) {
		_, err := encoder.SourceSize(t.Context(), filepath.Join(t.TempDir(), "missing.orig"))
		require.ErrorIs(t, err, ErrSourceUnreadable)
	})
}

// libvips chooses a loader from the file's content, so a file in any other format has to be refused even when it gets past the format detection
func TestEncoderOnlyLoadsTheAcceptedFormats(t *testing.T) {
	encoder := newTestEncoder(t)

	img, err := vips.Black(40, 30)
	require.NoError(t, err)
	defer img.Close()

	accepted := map[string]func() ([]byte, *vips.ImageMetadata, error){
		"jpeg": func() ([]byte, *vips.ImageMetadata, error) { return img.ExportJpeg(vips.NewJpegExportParams()) },
		"png":  func() ([]byte, *vips.ImageMetadata, error) { return img.ExportPng(vips.NewPngExportParams()) },
		"webp": func() ([]byte, *vips.ImageMetadata, error) { return img.ExportWebp(vips.NewWebpExportParams()) },
		"avif": func() ([]byte, *vips.ImageMetadata, error) { return img.ExportAvif(vips.NewAvifExportParams()) },
	}
	for name, export := range accepted {
		t.Run("accepts "+name, func(t *testing.T) {
			data, _, err := export()
			require.NoError(t, err)
			size, err := encoder.SourceSize(t.Context(), testSourceFile(t, data))
			require.NoError(t, err)
			assert.Equal(t, Resolution{Width: 40, Height: 30}, size)
		})
	}

	tiff, _, err := img.ExportTiff(vips.NewTiffExportParams())
	require.NoError(t, err)
	var gifData bytes.Buffer
	err = gif.Encode(&gifData, image.NewPaletted(image.Rect(0, 0, 40, 30), color.Palette{color.Black}), nil)
	require.NoError(t, err)

	const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="40" height="30"><rect width="40" height="30"/></svg>`
	pixels := strings.Repeat("\x00", 40*30*3)
	refused := map[string][]byte{
		"svg":  []byte(svg),
		"ppm":  []byte("P6\n40 30\n255\n" + pixels),
		"gif":  gifData.Bytes(),
		"tiff": tiff,
		// These open with what an AVIF file has in the same place
		"svg passing for avif": []byte("<!--ftypavif-->\n" + svg),
		"ppm passing for avif": []byte("P6\n#ftypavif\n40 30\n255\n" + pixels),
	}
	for name, data := range refused {
		t.Run("refuses "+name, func(t *testing.T) {
			source := testSourceFile(t, data)
			_, err := encoder.SourceSize(t.Context(), source)
			require.ErrorIs(t, err, ErrSourceUnreadable)

			_, err = encoder.Generate(t.Context(), Request{
				Source:     source,
				Format:     FormatPNG,
				Resolution: Resolution{Width: 20, Height: 20},
				Fit:        FitContain,
			})
			require.ErrorIs(t, err, ErrSourceUnreadable)
		})
	}
}

// The limit is on the pixels the file really has, because an original can reach the store without going through an upload
func TestEncoderGenerateEnforcesThePixelLimit(t *testing.T) {
	newTestEncoder(t)
	encoder := NewEncoder(400 * 300)

	generate := func(source string, fit Fit) error {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     source,
			Format:     FormatPNG,
			Resolution: Resolution{Width: 20, Height: 20},
			Fit:        fit,
		})
		return err
	}

	for _, fit := range []Fit{FitContain, FitCover} {
		t.Run(string(fit), func(t *testing.T) {
			err := generate(testImage(t, 400, 300), fit)
			require.NoError(t, err, "a source exactly at the limit is accepted")

			err = generate(testImage(t, 401, 300), fit)
			require.ErrorIs(t, err, ErrSourceUnreadable)
			require.ErrorContains(t, err, "401x300 is over the limit of 120000 pixels")
		})
	}

	// Turning a source is what decodes all of it at once, so a rotated one is refused before that happens
	t.Run("rotated source is refused without being decoded", func(t *testing.T) {
		const width, height = 8000, 6000
		source := testRotatedJPEG(t, width, height)

		var before, after vips.MemoryStats
		vips.ReadVipsMemStats(&before)
		err := generate(source, FitContain)
		require.ErrorIs(t, err, ErrSourceUnreadable)
		vips.ReadVipsMemStats(&after)
		assert.Less(t, after.MemHigh-before.MemHigh, int64(width*height*3/10), "the image was decoded before it was refused")
	})
}

func TestEncoderCheckSourceSize(t *testing.T) {
	encoder := NewEncoder(100)

	for _, size := range []Resolution{{Width: 10, Height: 10}, {Width: 100, Height: 1}, {Width: 1, Height: 100}, {Width: 3, Height: 33}} {
		err := encoder.CheckSourceSize(size)
		require.NoError(t, err, size.String())
	}
	// The last one is the size a manifest could claim to make the product of its sides overflow
	for _, size := range []Resolution{{Width: 101, Height: 1}, {Width: 1, Height: 101}, {Width: 3, Height: 34}, {Width: math.MaxInt, Height: math.MaxInt}} {
		err := encoder.CheckSourceSize(size)
		require.ErrorIs(t, err, ErrSourceUnreadable, size.String())
	}
}

// govips reads a file whole and tries again when libvips can't make a thumbnail from it, which the encoder has to prevent
func TestEncoderGenerateNeverReadsTheSourceIntoTheHeap(t *testing.T) {
	encoder := newTestEncoder(t)

	// Encode a progressive JPEG, whose pixels are split across several scans, with an orientation that makes libvips decode it inside the thumbnail operation
	img, err := vips.Black(800, 600)
	require.NoError(t, err)
	defer img.Close()
	err = img.ToColorSpace(vips.InterpretationSRGB)
	require.NoError(t, err)
	err = img.SetOrientation(6)
	require.NoError(t, err)
	params := vips.NewJpegExportParams()
	params.Interlace = true
	data, _, err := img.ExportJpeg(params)
	require.NoError(t, err)

	// Break the header of the second scan, which is past what's read to learn the size, so the file looks fine until it's decoded
	scanMarker := []byte{0xff, 0xda}
	parts := bytes.SplitN(data, scanMarker, 3)
	require.Len(t, parts, 3, "the JPEG has a single scan")
	parts[2][2] = 9
	data = bytes.Join(parts, scanMarker)

	// The padding makes reading the whole file stand out from everything else the call allocates
	const padding = 8 << 20
	source := testSourceFile(t, append(data, make([]byte, padding)...))
	size, err := encoder.SourceSize(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, Resolution{Width: 600, Height: 800}, size)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = encoder.Generate(t.Context(), Request{
		Source:     source,
		Format:     FormatPNG,
		Resolution: Resolution{Width: 100, Height: 100},
		Fit:        FitContain,
	})
	runtime.ReadMemStats(&after)

	require.ErrorIs(t, err, ErrSourceUnreadable)
	// The error is the one from decoding, not one about a file that isn't there
	require.ErrorContains(t, err, "Bogus marker length")
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(padding/8), "the source was read into the Go heap")
}

// A variant generated by a retried job must produce the same result
func TestEncoderGenerateIsRepeatable(t *testing.T) {
	encoder := newTestEncoder(t)

	req := Request{
		Source:     testImage(t, 800, 600),
		Format:     FormatWebP,
		Quality:    80,
		Effort:     DefaultWebPEffort,
		Resolution: Resolution{Width: 100, Height: 100},
		Fit:        FitContain,
	}

	first, err := encoder.Generate(t.Context(), req)
	require.NoError(t, err)
	second, err := encoder.Generate(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, first, second)
}

func TestEncoderGenerateErrors(t *testing.T) {
	encoder := newTestEncoder(t)
	source := testImage(t, 400, 300)

	t.Run("empty resolution is not retryable", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     source,
			Format:     FormatWebP,
			Quality:    80,
			Resolution: Resolution{},
		})
		require.ErrorIs(t, err, ErrInvalidRequest)
	})

	t.Run("cover requires both sides", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     source,
			Format:     FormatWebP,
			Quality:    80,
			Resolution: Resolution{Width: 100},
			Fit:        FitCover,
		})
		require.ErrorIs(t, err, ErrInvalidRequest)
	})

	// Lossy formats carry their own quality, so there's nothing to fall back on when a request doesn't have one
	t.Run("lossy format without a quality", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     source,
			Format:     FormatWebP,
			Resolution: Resolution{Width: 100, Height: 100},
		})
		require.ErrorIs(t, err, ErrInvalidRequest)
	})

	t.Run("quality out of range", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     source,
			Format:     FormatWebP,
			Quality:    101,
			Resolution: Resolution{Width: 100, Height: 100},
		})
		require.ErrorIs(t, err, ErrInvalidRequest)
	})

	t.Run("effort out of range", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     source,
			Format:     FormatWebP,
			Quality:    80,
			Effort:     7,
			Resolution: Resolution{Width: 100, Height: 100},
		})
		require.ErrorIs(t, err, ErrInvalidRequest)
	})

	t.Run("effort on unsupported format", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     source,
			Format:     FormatJPEG,
			Quality:    80,
			Effort:     1,
			Resolution: Resolution{Width: 100, Height: 100},
		})
		require.ErrorIs(t, err, ErrInvalidRequest)
	})

	// PNG is lossless, so it's the one format that doesn't need a quality
	t.Run("lossless format without a quality", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     source,
			Format:     FormatPNG,
			Resolution: Resolution{Width: 100, Height: 100},
		})
		require.NoError(t, err)
	})

	t.Run("unsupported format", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     source,
			Format:     Format("tiff"),
			Quality:    80,
			Resolution: Resolution{Width: 100, Height: 100},
		})
		require.ErrorIs(t, err, ErrInvalidRequest)
	})

	t.Run("empty source", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Format:     FormatWebP,
			Quality:    80,
			Resolution: Resolution{Width: 100, Height: 100},
		})
		require.ErrorIs(t, err, ErrInvalidRequest)
	})

	t.Run("unreadable source is not retryable", func(t *testing.T) {
		_, err := encoder.Generate(t.Context(), Request{
			Source:     testSourceFile(t, []byte("hello world")),
			Format:     FormatWebP,
			Quality:    80,
			Resolution: Resolution{Width: 100, Height: 100},
		})
		require.ErrorIs(t, err, ErrSourceUnreadable)
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := encoder.Generate(ctx, Request{
			Source:     source,
			Format:     FormatWebP,
			Quality:    80,
			Resolution: Resolution{Width: 100, Height: 100},
		})
		require.ErrorIs(t, err, context.Canceled)
	})
}
