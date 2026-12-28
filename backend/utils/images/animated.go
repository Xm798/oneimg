package images

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/draw"
	"image/gif"

	"github.com/chai2010/webp"
	"github.com/disintegration/imaging"
)

const (
	PosterMaxWidth       = 1920
	PosterMaxHeight      = 1920
	DefaultPosterQuality = 82
)

func normalizePosterQuality(quality int) int {
	if quality <= 0 || quality > 100 {
		return DefaultPosterQuality
	}
	return quality
}

func (s *ImageService) generateAnimatedPoster(img image.Image, quality int) ([]byte, error) {
	bounds := img.Bounds()
	if bounds.Dx() <= 0 || bounds.Dy() <= 0 {
		return nil, ErrUnsupportedFormat
	}
	poster := img
	if bounds.Dx() > PosterMaxWidth || bounds.Dy() > PosterMaxHeight {
		poster = imaging.Fit(img, PosterMaxWidth, PosterMaxHeight, imaging.Lanczos)
	}
	return s.convertToWebP(poster, quality)
}

func (s *ImageService) decodeFirstFrame(data []byte, format string, canvasW, canvasH int) (image.Image, error) {
	if s.decodeRaster != nil {
		return s.decodeRaster(data, format)
	}
	switch format {
	case "gif":
		return decodeGIFFirstFrame(data, canvasW, canvasH)
	case "webp":
		return decodeAnimatedWebPFirstFrame(data, canvasW, canvasH)
	default:
		return nil, ErrUnsupportedFormat
	}
}

func decodeGIFFirstFrame(data []byte, canvasW, canvasH int) (image.Image, error) {
	frame, err := gif.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid gif first frame", ErrUnsupportedFormat)
	}
	target := image.Rect(0, 0, canvasW, canvasH)
	if frame.Bounds() == target {
		return frame, nil
	}
	canvas := image.NewNRGBA(target)
	draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Src)
	return canvas, nil
}

func decodeAnimatedWebPFirstFrame(data []byte, canvasW, canvasH int) (image.Image, error) {
	if len(data) < 20 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil, ErrUnsupportedFormat
	}
	chunks, err := riffChunks(data[12:])
	if err != nil {
		return nil, err
	}
	var firstANMF []byte
	for _, chunk := range chunks {
		if chunk.kind == "ANMF" {
			firstANMF = chunk.data
			break
		}
	}
	if len(firstANMF) < 16 {
		return nil, ErrUnsupportedFormat
	}

	x, y := uint24(firstANMF[:3])*2, uint24(firstANMF[3:6])*2
	fw, fh := uint24(firstANMF[6:9])+1, uint24(firstANMF[9:12])+1

	inner, err := riffChunks(firstANMF[16:])
	if err != nil {
		return nil, err
	}
	var (
		alphChunk *riffChunk
		bitstream *riffChunk
	)
	for i := range inner {
		sub := &inner[i]
		switch sub.kind {
		case "ALPH":
			alphChunk = sub
		case "VP8 ", "VP8L":
			if bitstream != nil {
				return nil, ErrUnsupportedFormat
			}
			bitstream = sub
		}
	}
	if bitstream == nil {
		return nil, ErrUnsupportedFormat
	}

	staticFrame := buildStaticFrameWebP(fw, fh, alphChunk, *bitstream)
	frame, err := webp.Decode(bytes.NewReader(staticFrame))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid webp first frame", ErrUnsupportedFormat)
	}

	target := image.Rect(0, 0, canvasW, canvasH)
	if x == 0 && y == 0 && frame.Bounds() == target {
		return frame, nil
	}
	// Browsers ignore the ANIM background color, which many encoders set to opaque
	// white, and start from a transparent canvas. The first frame then needs no
	// blending, and copying RGBA to RGBA keeps the decoder's straight alpha values.
	canvas := image.NewRGBA(target)
	draw.Draw(canvas, image.Rect(x, y, x+fw, y+fh), frame, frame.Bounds().Min, draw.Src)
	return canvas, nil
}

func buildStaticFrameWebP(width, height int, alph *riffChunk, bitstream riffChunk) []byte {
	out := make([]byte, 12, 64+len(bitstream.data))
	copy(out[:4], "RIFF")
	copy(out[8:12], "WEBP")
	if alph != nil {
		var vp8x [10]byte
		vp8x[0] = 0x10 // Alpha flag
		putUint24(vp8x[4:7], width-1)
		putUint24(vp8x[7:10], height-1)
		out = appendRIFFChunk(out, "VP8X", vp8x[:])
		out = appendRIFFChunk(out, alph.kind, alph.data)
	}
	out = appendRIFFChunk(out, bitstream.kind, bitstream.data)
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out
}

func putUint24(dst []byte, v int) {
	dst[0] = byte(v)
	dst[1] = byte(v >> 8)
	dst[2] = byte(v >> 16)
}

// isAnimatedGIF scans GIF block headers without decoding LZW pixels and returns true when >= 2 image frames exist.
func isAnimatedGIF(data []byte) (bool, error) {
	if len(data) < 13 {
		return false, ErrUnsupportedFormat
	}
	header := string(data[:6])
	if header != "GIF87a" && header != "GIF89a" {
		return false, ErrUnsupportedFormat
	}
	gctSize := 0
	if data[10]&0x80 != 0 {
		gctSize = 3 * (1 << ((data[10] & 0x07) + 1))
	}
	if 13+gctSize > len(data) {
		return false, ErrUnsupportedFormat
	}
	pos := 13 + gctSize
	frames := 0
	for pos < len(data) {
		switch data[pos] {
		case 0x3b:
			if frames == 0 {
				return false, ErrUnsupportedFormat
			}
			return frames > 1, nil
		case 0x2c:
			if pos+10 > len(data) {
				return false, ErrUnsupportedFormat
			}
			lctSize := 0
			if data[pos+9]&0x80 != 0 {
				lctSize = 3 * (1 << ((data[pos+9] & 0x07) + 1))
			}
			lzwPos := pos + 10 + lctSize
			if lzwPos >= len(data) {
				return false, ErrUnsupportedFormat
			}
			nextPos, ok := skipGIFSubBlocks(data, lzwPos+1)
			if !ok {
				return false, ErrUnsupportedFormat
			}
			frames++
			if frames > 1 {
				return true, nil
			}
			pos = nextPos
		case 0x21:
			if pos+2 > len(data) {
				return false, ErrUnsupportedFormat
			}
			nextPos, ok := skipGIFSubBlocks(data, pos+2)
			if !ok {
				return false, ErrUnsupportedFormat
			}
			pos = nextPos
		default:
			return false, ErrUnsupportedFormat
		}
	}
	if frames == 0 {
		return false, ErrUnsupportedFormat
	}
	return frames > 1, nil
}
