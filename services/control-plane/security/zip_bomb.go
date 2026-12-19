package security

import (
	"archive/zip"
	"bytes"
	"errors"
	"strings"

	"github.com/lob-bench/control-plane/apierrors"
)

const (
	maxUncompressed = int64(500) * 1024 * 1024 // 500MB
	maxRatio        = 100                       // compressed:uncompressed
	maxEntries      = 10000
)

// ValidateZipBytes parses an uploaded zip archive in memory and rejects
// decompression bombs, malformed zips, and path-traversal entries.
func ValidateZipBytes(data []byte) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return &apierrors.ErrValidation{Field: "file", Message: "invalid zip archive"}
	}
	if len(zr.File) > maxEntries {
		return &apierrors.ErrValidation{Field: "file", Message: "ZIP_BOMB: too many entries"}
	}
	var totalUncompressed, totalCompressed int64
	for _, f := range zr.File {
		name := f.Name
		if strings.Contains(name, "..") || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
			return &apierrors.ErrValidation{Field: "file", Message: "PATH_TRAVERSAL"}
		}
		totalUncompressed += int64(f.UncompressedSize64)
		totalCompressed += int64(f.CompressedSize64)
		if totalUncompressed > maxUncompressed || errors.Is(err, zip.ErrFormat) {
			return &apierrors.ErrValidation{Field: "file", Message: "ZIP_BOMB: uncompressed size exceeds limit"}
		}
	}
	if totalCompressed > 0 && totalUncompressed/totalCompressed > maxRatio {
		return &apierrors.ErrValidation{Field: "file", Message: "ZIP_BOMB: compression ratio too high"}
	}
	return nil
}
