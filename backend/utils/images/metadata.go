package images

import (
	"bytes"
	"encoding/binary"
	"strings"
)

var (
	pngSignature    = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	jpegExifPrefix  = []byte("Exif\x00\x00")
	jpegICCPrefix   = []byte("ICC_PROFILE\x00")
	gifXMPAppHeader = []byte("XMP DataXMP")
)

// StripMetadata removes privacy-sensitive container metadata (EXIF/GPS/XMP/IPTC/comments)
// from raster images without re-encoding pixels.
// For JPEG, non-default EXIF Orientation (2..8) is preserved in a minimal synthesized APP1 segment,
// and ICC color profiles (APP2 ICC_PROFILE) are retained.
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

func stripJPEGMetadata(data []byte) ([]byte, error) {
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		return nil, ErrUnsupportedFormat
	}

	body := make([]byte, 0, len(data)-2)
	var orientation uint16
	foundOrientation := false
	sawSOS := false

	pos := 2
	for pos < len(data) {
		if data[pos] != 0xff {
			return nil, ErrUnsupportedFormat
		}
		for pos < len(data) && data[pos] == 0xff {
			pos++
		}
		if pos >= len(data) {
			return nil, ErrUnsupportedFormat
		}
		marker := data[pos]
		pos++

		if marker == 0x00 || marker == 0xd8 || marker == 0xd9 {
			return nil, ErrUnsupportedFormat
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			body = append(body, 0xff, marker)
			continue
		}
		if marker == 0xda {
			if pos+2 > len(data) {
				return nil, ErrUnsupportedFormat
			}
			segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
			if segLen < 2 || pos+segLen > len(data) {
				return nil, ErrUnsupportedFormat
			}
			body = append(body, 0xff, 0xda)
			body = append(body, data[pos:]...)
			sawSOS = true
			break
		}

		if pos+2 > len(data) {
			return nil, ErrUnsupportedFormat
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(data) {
			return nil, ErrUnsupportedFormat
		}
		payload := data[pos+2 : pos+segLen]
		segEnd := pos + segLen

		switch {
		case marker == 0xe1:
			if !foundOrientation && bytes.HasPrefix(payload, jpegExifPrefix) {
				if o := extractTIFFOrientation(payload[len(jpegExifPrefix):]); o >= 1 && o <= 8 {
					orientation = o
					foundOrientation = true
				}
			}
		case marker == 0xe2:
			if bytes.HasPrefix(payload, jpegICCPrefix) {
				body = append(body, 0xff, marker)
				body = append(body, data[pos:segEnd]...)
			}
		case marker == 0xe0 || marker == 0xee:
			body = append(body, 0xff, marker)
			body = append(body, data[pos:segEnd]...)
		case (marker >= 0xe3 && marker <= 0xed) || marker == 0xef || marker == 0xfe:
			// Strip APP3..APP13 (including Picture Info/Ducky, IPTC/Photoshop), APP15, and COM.
		default:
			body = append(body, 0xff, marker)
			body = append(body, data[pos:segEnd]...)
		}

		pos = segEnd
	}

	if !sawSOS {
		return nil, ErrUnsupportedFormat
	}

	var orientSeg []byte
	if orientation >= 2 && orientation <= 8 {
		orientSeg = buildJPEGOrientationAPP1(orientation)
	}
	out := make([]byte, 0, 2+len(orientSeg)+len(body))
	out = append(out, 0xff, 0xd8)
	out = append(out, orientSeg...)
	out = append(out, body...)
	return out, nil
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

func buildJPEGOrientationAPP1(orientation uint16) []byte {
	return []byte{
		0xff, 0xe1,
		0x00, 0x22,
		'E', 'x', 'i', 'f', 0x00, 0x00,
		'I', 'I',
		0x2a, 0x00,
		0x08, 0x00, 0x00, 0x00,
		0x01, 0x00,
		0x12, 0x01,
		0x03, 0x00,
		0x01, 0x00, 0x00, 0x00,
		byte(orientation), 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
}

func stripPNGMetadata(data []byte) ([]byte, error) {
	if len(data) < len(pngSignature) || !bytes.Equal(data[:len(pngSignature)], pngSignature) {
		return nil, ErrUnsupportedFormat
	}

	out := make([]byte, 0, len(data))
	out = append(out, pngSignature...)

	pos := len(pngSignature)
	for pos < len(data) {
		if pos+12 > len(data) {
			return nil, ErrUnsupportedFormat
		}
		chunkLen := uint64(binary.BigEndian.Uint32(data[pos : pos+4]))
		if chunkLen > 0x7fffffff || chunkLen > uint64(len(data)-pos-12) {
			return nil, ErrUnsupportedFormat
		}
		chunkType := string(data[pos+4 : pos+8])
		chunkEnd := pos + 12 + int(chunkLen)
		if pos == len(pngSignature) && chunkType != "IHDR" {
			return nil, ErrUnsupportedFormat
		}

		switch chunkType {
		case "eXIf", "tEXt", "zTXt", "iTXt", "tIME":
			// Strip ancillary metadata chunks.
		case "IEND":
			if chunkLen != 0 {
				return nil, ErrUnsupportedFormat
			}
			out = append(out, data[pos:chunkEnd]...)
			return out, nil
		default:
			out = append(out, data[pos:chunkEnd]...)
		}
		pos = chunkEnd
	}
	return nil, ErrUnsupportedFormat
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

	out := make([]byte, 12, len(data))
	copy(out[:4], "RIFF")
	copy(out[8:12], "WEBP")

	hasImageChunk := false
	for _, chunk := range chunks {
		switch chunk.kind {
		case "EXIF", "XMP ":
			continue
		case "VP8X":
			if len(chunk.data) != 10 {
				return nil, ErrUnsupportedFormat
			}
			payload := append([]byte(nil), chunk.data...)
			payload[0] &^= 0x0c
			out = appendRIFFChunk(out, chunk.kind, payload)
		default:
			if chunk.kind == "VP8 " || chunk.kind == "VP8L" || chunk.kind == "ANMF" {
				hasImageChunk = true
			}
			out = appendRIFFChunk(out, chunk.kind, chunk.data)
		}
	}
	if !hasImageChunk {
		return nil, ErrUnsupportedFormat
	}
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out, nil
}

func appendRIFFChunk(dst []byte, kind string, payload []byte) []byte {
	dst = append(dst, kind...)
	var sizeBuf [4]byte
	binary.LittleEndian.PutUint32(sizeBuf[:], uint32(len(payload)))
	dst = append(dst, sizeBuf[:]...)
	dst = append(dst, payload...)
	if len(payload)%2 == 1 {
		dst = append(dst, 0)
	}
	return dst
}

func stripGIFMetadata(data []byte) ([]byte, error) {
	if len(data) < 13 {
		return nil, ErrUnsupportedFormat
	}
	header := string(data[:6])
	if header != "GIF87a" && header != "GIF89a" {
		return nil, ErrUnsupportedFormat
	}

	gctSize := 0
	if data[10]&0x80 != 0 {
		gctSize = 3 * (1 << ((data[10] & 0x07) + 1))
	}
	if 13+gctSize > len(data) {
		return nil, ErrUnsupportedFormat
	}

	out := make([]byte, 0, len(data))
	out = append(out, data[:13+gctSize]...)
	pos := 13 + gctSize
	hasImage := false

	for pos < len(data) {
		switch data[pos] {
		case 0x3b:
			if !hasImage {
				return nil, ErrUnsupportedFormat
			}
			out = append(out, 0x3b)
			return out, nil
		case 0x2c:
			if pos+10 > len(data) {
				return nil, ErrUnsupportedFormat
			}
			lctSize := 0
			if data[pos+9]&0x80 != 0 {
				lctSize = 3 * (1 << ((data[pos+9] & 0x07) + 1))
			}
			lzwPos := pos + 10 + lctSize
			if lzwPos >= len(data) {
				return nil, ErrUnsupportedFormat
			}
			nextPos, ok := skipGIFSubBlocks(data, lzwPos+1)
			if !ok {
				return nil, ErrUnsupportedFormat
			}
			out = append(out, data[pos:nextPos]...)
			pos = nextPos
			hasImage = true
		case 0x21:
			if pos+2 > len(data) {
				return nil, ErrUnsupportedFormat
			}
			switch data[pos+1] {
			case 0xfe:
				nextPos, ok := skipGIFSubBlocks(data, pos+2)
				if !ok {
					return nil, ErrUnsupportedFormat
				}
				pos = nextPos
			case 0xff:
				if pos+3 > len(data) {
					return nil, ErrUnsupportedFormat
				}
				blockSize := int(data[pos+2])
				if pos+3+blockSize > len(data) {
					return nil, ErrUnsupportedFormat
				}
				appHeader := data[pos+3 : pos+3+blockSize]
				nextPos, ok := skipGIFSubBlocks(data, pos+3+blockSize)
				if !ok {
					return nil, ErrUnsupportedFormat
				}
				if !bytes.Equal(appHeader, gifXMPAppHeader) {
					out = append(out, data[pos:nextPos]...)
				}
				pos = nextPos
			default:
				nextPos, ok := skipGIFSubBlocks(data, pos+2)
				if !ok {
					return nil, ErrUnsupportedFormat
				}
				out = append(out, data[pos:nextPos]...)
				pos = nextPos
			}
		default:
			return nil, ErrUnsupportedFormat
		}
	}
	return nil, ErrUnsupportedFormat
}

func skipGIFSubBlocks(data []byte, pos int) (int, bool) {
	for {
		if pos >= len(data) {
			return 0, false
		}
		subLen := int(data[pos])
		pos++
		if subLen == 0 {
			return pos, true
		}
		if pos+subLen > len(data) {
			return 0, false
		}
		pos += subLen
	}
}
