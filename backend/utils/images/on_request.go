package images

import (
	"context"
	"strings"

	"oneimg/backend/models"
)

// CanConvertOnRequest reports whether a stored image may be served as WebP. The
// formats excluded from conversion on upload are excluded here too.
func CanConvertOnRequest(image models.Image, setting models.Settings) bool {
	format := strings.TrimPrefix(normalizeFormatToken(image.MimeType), "image/")
	switch format {
	case "jpeg", "png", "gif":
	default:
		return false
	}
	return !image.IsAnimated && !(&ImageService{}).shouldSkipCompression(format, image.MimeType, setting.SkipCompressFormat)
}

// EncodeOnRequest returns the WebP version of a stored image, or nil when it does
// not save enough to replace the original. It returns ErrProcessingBusy instead of
// waiting, and uploads wait for it.
func (s *ImageService) EncodeOnRequest(ctx context.Context, data []byte, quality int) ([]byte, error) {
	release, err := acquireBackgroundProcessing(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	img, _, err := s.decodeBytes(data)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	encoded, err := s.convertToWebP(img, normalizeMainImageQuality(quality))
	if err != nil || !shouldUseWebP(data, encoded) {
		return nil, err
	}
	return encoded, nil
}
