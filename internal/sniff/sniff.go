// Package sniff recognizes the image formats provino accepts as sources from their leading bytes
//
// A file's name and the content type a client declares are both under the client's control, so an upload's format is decided from its content alone
package sniff

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
)

// Formats are the source formats provino accepts, by the extension the original is stored with
var Formats = []string{"jpg", "png", "webp", "avif", "heic", "heif"}

// NormalizeFormat returns the name a source format is stored under, accepting it the way people write it: in any case, with a leading dot, and "jpeg" for "jpg"
// The second result is false for a format that isn't one of Formats
func NormalizeFormat(format string) (string, bool) {
	format = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))
	if format == "jpeg" {
		format = "jpg"
	}
	if !slices.Contains(Formats, format) {
		return "", false
	}
	return format, true
}

// HeaderSize is how many leading bytes Detect needs to see
// It's enough for every signature, including the brand list of an ISO media file
const HeaderSize = 512

// Bounds on the size of the "ftyp" box that opens an ISO media file, in bytes
// The smallest holds the major brand and the minor version, and the largest is the one libvips recognizes
const (
	minFtypSize = 16
	maxFtypSize = 2048
)

// Detect returns the format of a file from its leading bytes, along with its MIME type
// It returns false when the bytes don't start a file in one of the accepted formats
func Detect(header []byte) (format string, contentType string, ok bool) {
	switch {
	case bytes.HasPrefix(header, []byte{0xFF, 0xD8, 0xFF}):
		return "jpg", "image/jpeg", true
	case bytes.HasPrefix(header, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}):
		return "png", "image/png", true
	case len(header) >= 12 && bytes.Equal(header[0:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WEBP")):
		return "webp", "image/webp", true
	}

	return detectISOMedia(header)
}

// Recognize AVIF and HEIF from the brands in the "ftyp" box that opens an ISO base media file
//
// The major brand names the specific format most of the time, but the generic image brands ("mif1", "msf1") leave it to the compatible brands, so every brand is considered: an AVIF brand anywhere makes the file AVIF, an HEVC brand makes it HEIC, and a file with only the generic brands is HEIF
func detectISOMedia(header []byte) (string, string, bool) {
	if len(header) < minFtypSize || !bytes.Equal(header[4:8], []byte("ftyp")) {
		return "", "", false
	}

	// The box declares its own size, in the four bytes that open the file, and the brands that fill it are four bytes each
	// A size that can't be real is refused, because those bytes can also start a file of another format: "<!--ftypavif-->" opens a valid SVG
	size := int(binary.BigEndian.Uint32(header[0:4]))
	if size < minFtypSize || size > maxFtypSize || size%4 != 0 {
		return "", "", false
	}

	// The size bounds the brand list, and a box larger than what was read is cut to what's available
	size = min(size, len(header))

	// The major brand is at 8, the minor version at 12, and the compatible brands follow in groups of four bytes
	brands := make([]string, 0, (size-12)/4)
	brands = append(brands, string(header[8:12]))
	for offset := 16; offset+4 <= size; offset += 4 {
		brands = append(brands, string(header[offset:offset+4]))
	}

	var avif, heic, heif bool
	for _, brand := range brands {
		switch brand {
		case "avif", "avis":
			avif = true
		case "heic", "heix", "hevc", "hevx", "heim", "heis":
			heic = true
		case "mif1", "msf1":
			heif = true
		}
	}

	switch {
	case avif:
		return "avif", "image/avif", true
	case heic:
		return "heic", "image/heic", true
	case heif:
		return "heif", "image/heif", true
	default:
		return "", "", false
	}
}
