package images

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"strings"

	"oneimg/backend/models"

	"github.com/disintegration/imaging"
)

var (
	pngSignature   = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	exifPrefix     = []byte("Exif\x00\x00")
	jpegJFIFPrefix = []byte("JFIF\x00")
	jpegICCPrefix  = []byte("ICC_PROFILE\x00")
	jpegAdobeID    = []byte("Adobe")
)

const (
	jpegSOS  = 0xda
	jpegEOI  = 0xd9
	jpegCOM  = 0xfe
	jpegAPP0 = 0xe0

	gifImage     = 0x2c
	gifExtension = 0x21
	gifTrailer   = 0x3b
)

// ErrMetadataUnreadable means the container could not be rewritten without its
// metadata, so storing the original bytes could leak it.
var ErrMetadataUnreadable = fmt.Errorf("%w: metadata cannot be removed", ErrUnsupportedFormat)

// StripMetadata rewrites the container of a raster image without EXIF, GPS, XMP,
// IPTC, comments, embedded previews and data after the end of the image. The
// compressed pixels are copied unchanged. Color profiles are kept, and an EXIF
// Orientation other than 1 is kept in a minimal EXIF block.
func StripMetadata(data []byte, format string) ([]byte, error) {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")) {
	case "jpeg", "jpg":
		return stripJPEGMetadata(data)
	case "png":
		return stripPNGMetadata(data)
	case "webp":
		return stripWebPMetadata(data)
	case "gif":
		return stripGIFMetadata(data)
	default:
		return nil, ErrUnsupportedFormat
	}
}

// preservedBytes returns what to store when an image keeps its own encoding.
// before and animated are what inspectConfig returned for data.
func preservedBytes(data []byte, format string, before image.Config, animated bool, setting models.Settings) ([]byte, error) {
	if !setting.StripMetadata {
		return data, nil
	}
	stripped, err := StripMetadata(data, format)
	if err != nil {
		return nil, ErrMetadataUnreadable
	}
	after, formatAfter, animatedAfter, err := inspectConfig(stripped)
	if err != nil || formatAfter != format || animatedAfter != animated || after.Width != before.Width || after.Height != before.Height {
		return nil, ErrMetadataUnreadable
	}
	return stripped, nil
}

// imageOrientation returns the EXIF Orientation (1..8), or 1 when there is none.
func imageOrientation(data []byte, format string) uint16 {
	switch format {
	case "jpeg":
		for pos := 2; pos < len(data); {
			marker, payload, next, ok := nextJPEGSegment(data, pos)
			if !ok || marker == jpegSOS || marker == jpegEOI {
				break
			}
			if marker == 0xe1 && bytes.HasPrefix(payload, exifPrefix) {
				if o := extractTIFFOrientation(payload[len(exifPrefix):]); o != 0 {
					return o
				}
			}
			pos = next
		}
	case "png":
		for pos := len(pngSignature); pos < len(data); {
			kind, payload, next, ok := nextPNGChunk(data, pos)
			if !ok || kind == "IEND" {
				break
			}
			if kind == "eXIf" {
				if o := extractTIFFOrientation(bytes.TrimPrefix(payload, exifPrefix)); o != 0 {
					return o
				}
			}
			pos = next
		}
	case "webp":
		if len(data) < 12 {
			return 1
		}
		chunks, err := riffChunks(data[12:])
		// Only the extended format defines an EXIF chunk.
		if err != nil || len(chunks) == 0 || chunks[0].kind != "VP8X" {
			return 1
		}
		for _, chunk := range chunks {
			if chunk.kind == "EXIF" {
				if o := extractTIFFOrientation(bytes.TrimPrefix(chunk.data, exifPrefix)); o != 0 {
					return o
				}
			}
		}
	}
	return 1
}

func applyOrientation(img image.Image, orientation uint16) image.Image {
	switch orientation {
	case 2:
		return imaging.FlipH(img)
	case 3:
		return imaging.Rotate180(img)
	case 4:
		return imaging.FlipV(img)
	case 5:
		return imaging.Transpose(img)
	case 6:
		return imaging.Rotate270(img)
	case 7:
		return imaging.Transverse(img)
	case 8:
		return imaging.Rotate90(img)
	default:
		return img
	}
}

// nextJPEGSegment finds the next marker segment at or after pos. Like libjpeg and
// image/jpeg it skips stray bytes, stuffed zeros and restart markers between segments.
func nextJPEGSegment(data []byte, pos int) (marker byte, payload []byte, next int, ok bool) {
	for {
		stray := bytes.IndexByte(data[pos:], 0xff)
		if stray < 0 {
			return 0, nil, 0, false
		}
		pos += stray
		for pos < len(data) && data[pos] == 0xff {
			pos++
		}
		if pos == len(data) {
			return 0, nil, 0, false
		}
		marker = data[pos]
		pos++
		if marker == 0 || isJPEGRestart(marker) {
			continue
		}
		if marker == jpegEOI {
			return marker, nil, pos, true
		}
		if len(data)-pos < 2 {
			return 0, nil, 0, false
		}
		size := int(binary.BigEndian.Uint16(data[pos:]))
		if size < 2 || size > len(data)-pos {
			return 0, nil, 0, false
		}
		return marker, data[pos+2 : pos+size], pos + size, true
	}
}

func isJPEGRestart(marker byte) bool { return marker >= 0xd0 && marker <= 0xd7 }

// jpegScanEnd returns the position of the first marker after the entropy-coded data at pos.
func jpegScanEnd(data []byte, pos int) int {
	for {
		i := bytes.IndexByte(data[pos:], 0xff)
		if i < 0 || pos+i+1 == len(data) {
			return len(data)
		}
		pos += i
		if next := data[pos+1]; next != 0 && !isJPEGRestart(next) {
			return pos
		}
		pos += 2
	}
}

func appendJPEGSegment(dst []byte, marker byte, payload []byte) []byte {
	size := len(payload) + 2
	dst = append(dst, 0xff, marker, byte(size>>8), byte(size))
	return append(dst, payload...)
}

func stripJPEGMetadata(data []byte) ([]byte, error) {
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		return nil, ErrUnsupportedFormat
	}
	out := make([]byte, 0, len(data)+64)
	out = append(out, 0xff, 0xd8)
	if o := imageOrientation(data, "jpeg"); o != 1 {
		out = append(out, buildJPEGOrientationAPP1(o)...)
	}

	sawScan := false
	for pos := 2; ; {
		marker, payload, next, ok := nextJPEGSegment(data, pos)
		if !ok {
			return nil, ErrUnsupportedFormat
		}
		pos = next
		switch {
		case marker == jpegEOI:
			if !sawScan {
				return nil, ErrUnsupportedFormat
			}
			// Later bytes are secondary images (MPF, gain maps) or appended video,
			// each with metadata of its own.
			return append(out, 0xff, jpegEOI), nil
		case marker == jpegSOS:
			out = appendJPEGSegment(out, marker, payload)
			pos = jpegScanEnd(data, next)
			out = append(out, data[next:pos]...)
			sawScan = true
		case marker == jpegAPP0:
			if !bytes.HasPrefix(payload, jpegJFIFPrefix) {
				continue
			}
			if len(payload) >= 14 {
				// The last two bytes are the size of the preview that follows them.
				payload = append(payload[:12:12], 0, 0)
			}
			out = appendJPEGSegment(out, marker, payload)
		case marker == 0xe2:
			if bytes.HasPrefix(payload, jpegICCPrefix) {
				out = appendJPEGSegment(out, marker, payload)
			}
		case marker == 0xee:
			// The Adobe segment selects the color transform and is 12 bytes long.
			if len(payload) >= 12 && bytes.HasPrefix(payload, jpegAdobeID) {
				out = appendJPEGSegment(out, marker, payload[:12])
			}
		case marker > jpegAPP0 && marker <= 0xef, marker == jpegCOM:
		case marker >= 0xc0 && marker <= 0xcf, marker >= 0xdb && marker <= 0xdd:
			// Frame headers, Huffman, arithmetic and quantization tables, line count
			// and restart interval.
			out = appendJPEGSegment(out, marker, payload)
		default:
			return nil, ErrUnsupportedFormat
		}
	}
}

func extractTIFFOrientation(tiff []byte) uint16 {
	if len(tiff) < 8 {
		return 0
	}
	var order binary.ByteOrder
	switch {
	case tiff[0] == 'I' && tiff[1] == 'I':
		order = binary.LittleEndian
	case tiff[0] == 'M' && tiff[1] == 'M':
		order = binary.BigEndian
	default:
		return 0
	}
	if order.Uint16(tiff[2:4]) != 42 {
		return 0
	}
	ifdOffset := uint64(order.Uint32(tiff[4:8]))
	if ifdOffset < 8 || ifdOffset+2 > uint64(len(tiff)) {
		return 0
	}
	count := uint64(order.Uint16(tiff[ifdOffset : ifdOffset+2]))
	entriesStart := ifdOffset + 2
	for i := uint64(0); i < count; i++ {
		entryPos := entriesStart + i*12
		if entryPos+12 > uint64(len(tiff)) {
			return 0
		}
		tag := order.Uint16(tiff[entryPos : entryPos+2])
		if tag != 0x0112 {
			continue
		}
		typ := order.Uint16(tiff[entryPos+2 : entryPos+4])
		valCount := order.Uint32(tiff[entryPos+4 : entryPos+8])
		if typ != 3 || valCount != 1 {
			return 0
		}
		val := order.Uint16(tiff[entryPos+8 : entryPos+10])
		if val >= 1 && val <= 8 {
			return val
		}
		return 0
	}
	return 0
}

// orientationTIFF is an EXIF body holding only IFD0 Orientation.
func orientationTIFF(orientation uint16) []byte {
	return []byte{
		'I', 'I', 0x2a, 0x00, 0x08, 0x00, 0x00, 0x00,
		0x01, 0x00,
		0x12, 0x01, 0x03, 0x00, 0x01, 0x00, 0x00, 0x00, byte(orientation), 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
}

func buildJPEGOrientationAPP1(orientation uint16) []byte {
	return appendJPEGSegment(nil, 0xe1, append(exifPrefix[:len(exifPrefix):len(exifPrefix)], orientationTIFF(orientation)...))
}

// pngImageChunks lists the ancillary chunks that affect rendering. Critical chunks
// are always kept; anything else may describe the image and is dropped.
var pngImageChunks = map[string]bool{
	"tRNS": true, "cHRM": true, "gAMA": true, "iCCP": true, "sBIT": true, "sRGB": true, "cICP": true,
	"mDCV": true, "cLLI": true, "bKGD": true, "hIST": true, "pHYs": true, "sPLT": true,
	"acTL": true, "fcTL": true, "fdAT": true,
}

func nextPNGChunk(data []byte, pos int) (kind string, payload []byte, next int, ok bool) {
	if len(data)-pos < 12 {
		return "", nil, 0, false
	}
	size := uint64(binary.BigEndian.Uint32(data[pos:]))
	if size > uint64(len(data)-pos-12) {
		return "", nil, 0, false
	}
	next = pos + 12 + int(size)
	return string(data[pos+4 : pos+8]), data[pos+8 : next-4], next, true
}

func appendPNGChunk(dst []byte, kind string, payload []byte) []byte {
	start := len(dst)
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(payload)))
	dst = append(dst, kind...)
	dst = append(dst, payload...)
	return binary.BigEndian.AppendUint32(dst, crc32.ChecksumIEEE(dst[start+4:]))
}

func stripPNGMetadata(data []byte) ([]byte, error) {
	if !bytes.HasPrefix(data, pngSignature) {
		return nil, ErrUnsupportedFormat
	}
	out := make([]byte, 0, len(data)+64)
	out = append(out, pngSignature...)
	for pos := len(pngSignature); ; {
		kind, payload, next, ok := nextPNGChunk(data, pos)
		if !ok || (kind == "IHDR") != (pos == len(pngSignature)) {
			return nil, ErrUnsupportedFormat
		}
		if critical := kind[0]&0x20 == 0; critical || pngImageChunks[kind] {
			out = append(out, data[pos:next]...)
		}
		switch kind {
		case "IHDR":
			// Ancillary EXIF is safest before the image data, where every reader looks.
			if o := imageOrientation(data, "png"); o != 1 {
				out = appendPNGChunk(out, "eXIf", orientationTIFF(o))
			}
		case "IEND":
			if len(payload) != 0 {
				return nil, ErrUnsupportedFormat
			}
			return out, nil
		}
		pos = next
	}
}

func stripWebPMetadata(data []byte) ([]byte, error) {
	if len(data) < 20 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil, ErrUnsupportedFormat
	}
	if uint64(binary.LittleEndian.Uint32(data[4:8]))+8 != uint64(len(data)) {
		return nil, ErrUnsupportedFormat
	}
	chunks, err := riffChunks(data[12:])
	if err != nil {
		return nil, ErrUnsupportedFormat
	}
	orientation := imageOrientation(data, "webp")

	out := make([]byte, 12, len(data)+64)
	copy(out[:4], "RIFF")
	copy(out[8:12], "WEBP")

	hasImageChunk := false
	for _, chunk := range chunks {
		switch chunk.kind {
		case "VP8X":
			if len(chunk.data) != 10 {
				return nil, ErrUnsupportedFormat
			}
			payload := append([]byte(nil), chunk.data...)
			payload[0] &^= webpEXIFFlag | webpXMPFlag
			if orientation != 1 {
				payload[0] |= webpEXIFFlag
			}
			out = appendRIFFChunk(out, chunk.kind, payload)
		case "VP8 ", "VP8L", "ANMF":
			hasImageChunk = true
			out = appendRIFFChunk(out, chunk.kind, chunk.data)
		case "ICCP", "ANIM", "ALPH":
			out = appendRIFFChunk(out, chunk.kind, chunk.data)
		}
	}
	if !hasImageChunk {
		return nil, ErrUnsupportedFormat
	}
	if orientation != 1 {
		out = appendRIFFChunk(out, "EXIF", orientationTIFF(orientation))
	}
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out, nil
}

const (
	webpXMPFlag  = 0x04
	webpEXIFFlag = 0x08
)

func appendRIFFChunk(dst []byte, kind string, payload []byte) []byte {
	dst = append(dst, kind...)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(payload)))
	dst = append(dst, payload...)
	if len(payload)%2 == 1 {
		dst = append(dst, 0)
	}
	return dst
}

// gifApplications lists the application extensions that affect rendering: loop
// counts and the color profile. Others, such as XMP or Photoshop IPTC, are metadata.
var gifApplications = map[string]bool{"NETSCAPE2.0": true, "ANIMEXTS1.0": true, "ICCRGBG1012": true}

// gifBlocks returns the position of the first block after the header and color table.
func gifBlocks(data []byte) (int, error) {
	if len(data) < 13 || (string(data[:6]) != "GIF87a" && string(data[:6]) != "GIF89a") {
		return 0, ErrUnsupportedFormat
	}
	pos := 13 + gifColorTableSize(data[10])
	if pos > len(data) {
		return 0, ErrUnsupportedFormat
	}
	return pos, nil
}

func gifColorTableSize(flags byte) int {
	if flags&0x80 == 0 {
		return 0
	}
	return 3 << (flags&0x07 + 1)
}

// gifBlockEnd returns the position after the image or extension block at pos.
func gifBlockEnd(data []byte, pos int) (int, error) {
	switch data[pos] {
	case gifImage:
		if len(data)-pos < 10 {
			return 0, ErrUnsupportedFormat
		}
		// Descriptor, local color table and LZW code size.
		pos += 10 + gifColorTableSize(data[pos+9]) + 1
	case gifExtension:
		pos += 2
	default:
		return 0, ErrUnsupportedFormat
	}
	for pos < len(data) {
		size := int(data[pos])
		pos += 1 + size
		if size == 0 {
			return pos, nil
		}
	}
	return 0, ErrUnsupportedFormat
}

// keepGIFBlock reports whether a complete block takes part in rendering.
func keepGIFBlock(block []byte) bool {
	if block[0] == gifImage {
		return true
	}
	switch block[1] {
	case 0xf9, 0x01: // Graphic control and plain text.
		return true
	case 0xff:
		size := int(block[2])
		return size == 11 && gifApplications[string(block[3:3+size])]
	default:
		return false
	}
}

func stripGIFMetadata(data []byte) ([]byte, error) {
	pos, err := gifBlocks(data)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(data)+1)
	out = append(out, data[:pos]...)
	hasImage := false
	// Some encoders omit the trailer, so the end of data after a complete block also ends the image.
	for pos < len(data) && data[pos] != gifTrailer {
		end, err := gifBlockEnd(data, pos)
		if err != nil {
			return nil, err
		}
		block := data[pos:end]
		if keepGIFBlock(block) {
			out = append(out, block...)
		}
		hasImage = hasImage || block[0] == gifImage
		pos = end
	}
	if !hasImage {
		return nil, ErrUnsupportedFormat
	}
	return append(out, gifTrailer), nil
}

// isAnimatedGIF walks GIF blocks without decoding pixels and reports whether there are at least two frames.
func isAnimatedGIF(data []byte) (bool, error) {
	pos, err := gifBlocks(data)
	if err != nil {
		return false, err
	}
	frames := 0
	for pos < len(data) && data[pos] != gifTrailer {
		if data[pos] == gifImage {
			frames++
		}
		if pos, err = gifBlockEnd(data, pos); err != nil {
			return false, err
		}
		if frames > 1 {
			return true, nil
		}
	}
	if frames == 0 {
		return false, ErrUnsupportedFormat
	}
	return false, nil
}
