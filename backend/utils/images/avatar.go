package images

import (
	"context"

	"github.com/disintegration/imaging"
)

const (
	AvatarSize    = 256
	AvatarQuality = 85
	// AvatarMaxBytes limits the uploaded original, independently of Settings.MaxFileSize.
	AvatarMaxBytes = 10 << 20
)

// EncodeAvatar center-crops a static raster image to a square WebP without the
// metadata of the original. It rejects animations, SVG and images over the pixel budget.
func (s *ImageService) EncodeAvatar(ctx context.Context, data []byte) ([]byte, error) {
	ctx, release, err := AcquireProcessing(ctx)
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
	return s.convertToWebP(imaging.Fill(img, AvatarSize, AvatarSize, imaging.Center, imaging.Lanczos), AvatarQuality)
}
