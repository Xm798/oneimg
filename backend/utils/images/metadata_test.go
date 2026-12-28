package images

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"testing"

	"github.com/chai2010/webp"
	"github.com/disintegration/imaging"

	"oneimg/backend/models"
)

func buildJPEGSegment(marker byte, payload []byte) []byte {
	segLen := uint16(len(payload) + 2)
	out := make([]byte, 0, len(payload)+4)
	out = append(out, 0xff, marker, byte(segLen>>8), byte(segLen))
	out = append(out, payload...)
	return out
}

func buildRichEXIFPayload(order binary.ByteOrder, orientation uint16, makeStr, modelStr string, includeGPS bool) []byte {
	var tiff bytes.Buffer
	if order == binary.LittleEndian {
		tiff.WriteString("II")
	} else {
		tiff.WriteString("MM")
	}
	_ = binary.Write(&tiff, order, uint16(42))
	_ = binary.Write(&tiff, order, uint32(8)) // IFD0 offset

	makeBytes := append([]byte(makeStr), 0)
	modelBytes := append([]byte(modelStr), 0)

	entryCount := uint16(3)
	if includeGPS {
		entryCount = 4
	}
	// IFD0 starts at offset 8: 2 (count) + entryCount*12 + 4 (next IFD)
	dataOffset := uint32(8 + 2 + int(entryCount)*12 + 4)
	makeOffset := dataOffset
	modelOffset := makeOffset + uint32(len(makeBytes))
	gpsIFDOffset := modelOffset + uint32(len(modelBytes))

	_ = binary.Write(&tiff, order, entryCount)

	// Tag 0x010F: Make (ASCII = 2)
	_ = binary.Write(&tiff, order, uint16(0x010f))
	_ = binary.Write(&tiff, order, uint16(2))
	_ = binary.Write(&tiff, order, uint32(len(makeBytes)))
	_ = binary.Write(&tiff, order, makeOffset)

	// Tag 0x0110: Model (ASCII = 2)
	_ = binary.Write(&tiff, order, uint16(0x0110))
	_ = binary.Write(&tiff, order, uint16(2))
	_ = binary.Write(&tiff, order, uint32(len(modelBytes)))
	_ = binary.Write(&tiff, order, modelOffset)

	// Tag 0x0112: Orientation (SHORT = 3, count = 1, left-justified in 4-byte value field)
	_ = binary.Write(&tiff, order, uint16(0x0112))
	_ = binary.Write(&tiff, order, uint16(3))
	_ = binary.Write(&tiff, order, uint32(1))
	_ = binary.Write(&tiff, order, orientation)
	_ = binary.Write(&tiff, order, uint16(0))

	if includeGPS {
		// Tag 0x8825: GPSInfo IFD pointer (LONG = 4)
		_ = binary.Write(&tiff, order, uint16(0x8825))
		_ = binary.Write(&tiff, order, uint16(4))
		_ = binary.Write(&tiff, order, uint32(1))
		_ = binary.Write(&tiff, order, gpsIFDOffset)
	}

	// Next IFD offset = 0
	_ = binary.Write(&tiff, order, uint32(0))

	tiff.Write(makeBytes)
	tiff.Write(modelBytes)
	if includeGPS {
		// Minimal GPS IFD with secret coordinate marker string
		gpsPayload := []byte("GPS-SECRET-35.6762N-139.6503E\x00")
		_ = binary.Write(&tiff, order, uint16(1))
		_ = binary.Write(&tiff, order, uint16(0x001b)) // GPSProcessingMethod
		_ = binary.Write(&tiff, order, uint16(2))
		_ = binary.Write(&tiff, order, uint32(len(gpsPayload)))
		_ = binary.Write(&tiff, order, gpsIFDOffset+2+12+4)
		_ = binary.Write(&tiff, order, uint32(0))
		tiff.Write(gpsPayload)
	}

	return append([]byte("Exif\x00\x00"), tiff.Bytes()...)
}

func injectJPEGSegments(baseJPEG []byte, segments ...[]byte) []byte {
	out := make([]byte, 0, len(baseJPEG)+256)
	out = append(out, baseJPEG[:2]...)
	for _, seg := range segments {
		out = append(out, seg...)
	}
	out = append(out, baseJPEG[2:]...)
	return out
}

func jpegScanFromSOS(t *testing.T, data []byte) []byte {
	t.Helper()
	pos := 2
	for pos < len(data) {
		if data[pos] != 0xff {
			t.Fatalf("unexpected non-marker byte at %d", pos)
		}
		for pos < len(data) && data[pos] == 0xff {
			pos++
		}
		marker := data[pos]
		pos++
		if marker == 0xda {
			return data[pos-2:]
		}
		if marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		segLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += segLen
	}
	t.Fatal("SOS marker not found")
	return nil
}

func buildPNGChunk(chunkType string, payload []byte) []byte {
	out := make([]byte, 0, 12+len(payload))
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	out = append(out, lenBuf[:]...)
	out = append(out, chunkType...)
	out = append(out, payload...)
	crc := crc32.ChecksumIEEE(out[4:])
	var crcBuf [4]byte
	binary.BigEndian.PutUint32(crcBuf[:], crc)
	out = append(out, crcBuf[:]...)
	return out
}

func injectPNGChunks(basePNG []byte, chunks ...[]byte) []byte {
	// IHDR is always 8 (sig) + 12 + 13 = 33 bytes
	ihdrEnd := 33
	out := make([]byte, 0, len(basePNG)+256)
	out = append(out, basePNG[:ihdrEnd]...)
	for _, chunk := range chunks {
		out = append(out, chunk...)
	}
	out = append(out, basePNG[ihdrEnd:]...)
	return out
}

func pngChunkTypes(t *testing.T, data []byte) []string {
	t.Helper()
	var types []string
	pos := len(pngSignature)
	for pos < len(data) {
		chunkLen := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		types = append(types, string(data[pos+4:pos+8]))
		pos += 12 + chunkLen
	}
	return types
}

func testStaticWebPBytes(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x*13 + y*7) % 256),
				G: uint8((x*5 + y*19) % 256),
				B: uint8((x*23 + y*3) % 256),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := webp.Encode(&buf, img, &webp.Options{Lossless: true}); err != nil {
		t.Fatalf("webp.Encode() error = %v", err)
	}
	return buf.Bytes()
}

func injectWebPMetadata(t *testing.T, baseWebP []byte, exif, xmp, iccp []byte) []byte {
	t.Helper()
	width, height, _, err := inspectWebP(baseWebP)
	if err != nil {
		t.Fatalf("inspectWebP(base) error = %v", err)
	}
	chunks, err := riffChunks(baseWebP[12:])
	if err != nil {
		t.Fatalf("riffChunks(base) error = %v", err)
	}

	vp8x := make([]byte, 10)
	if len(chunks) > 0 && chunks[0].kind == "VP8X" {
		copy(vp8x, chunks[0].data)
		chunks = chunks[1:]
	} else {
		w := width - 1
		h := height - 1
		vp8x[4] = byte(w)
		vp8x[5] = byte(w >> 8)
		vp8x[6] = byte(w >> 16)
		vp8x[7] = byte(h)
		vp8x[8] = byte(h >> 8)
		vp8x[9] = byte(h >> 16)
	}
	if len(iccp) > 0 {
		vp8x[0] |= 0x20
	}
	if len(exif) > 0 {
		vp8x[0] |= 0x08
	}
	if len(xmp) > 0 {
		vp8x[0] |= 0x04
	}

	out := make([]byte, 12)
	copy(out[:4], "RIFF")
	copy(out[8:12], "WEBP")
	out = appendRIFFChunk(out, "VP8X", vp8x)
	if len(iccp) > 0 {
		out = appendRIFFChunk(out, "ICCP", iccp)
	}
	for _, chunk := range chunks {
		out = appendRIFFChunk(out, chunk.kind, chunk.data)
	}
	if len(exif) > 0 {
		out = appendRIFFChunk(out, "EXIF", exif)
	}
	if len(xmp) > 0 {
		out = appendRIFFChunk(out, "XMP ", xmp)
	}
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out
}

func testAnimatedGIFBytes(t *testing.T) []byte {
	t.Helper()
	palette := color.Palette{
		color.RGBA{0, 0, 0, 255},
		color.RGBA{255, 0, 0, 255},
		color.RGBA{0, 255, 0, 255},
	}
	frame1 := image.NewPaletted(image.Rect(0, 0, 16, 16), palette)
	frame2 := image.NewPaletted(image.Rect(0, 0, 16, 16), palette)
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			frame1.SetColorIndex(x, y, uint8((x+y)%2))
			frame2.SetColorIndex(x, y, uint8((x*y)%3))
		}
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{
		Image:     []*image.Paletted{frame1, frame2},
		Delay:     []int{10, 20},
		LoopCount: 0,
	}); err != nil {
		t.Fatalf("gif.EncodeAll() error = %v", err)
	}
	return buf.Bytes()
}

func injectGIFMetadata(t *testing.T, baseGIF []byte, comment, xmpXML string, adobeMagicTrailer bool) []byte {
	t.Helper()
	if len(baseGIF) == 0 || baseGIF[len(baseGIF)-1] != 0x3b {
		t.Fatal("GIF must end with 0x3B trailer")
	}
	out := append([]byte(nil), baseGIF[:len(baseGIF)-1]...)

	if comment != "" {
		out = append(out, 0x21, 0xfe)
		for rem := []byte(comment); len(rem) > 0; {
			n := len(rem)
			if n > 255 {
				n = 255
			}
			out = append(out, byte(n))
			out = append(out, rem[:n]...)
			rem = rem[n:]
		}
		out = append(out, 0x00)
	}

	if xmpXML != "" {
		out = append(out, 0x21, 0xff, 0x0b)
		out = append(out, []byte("XMP DataXMP")...)
		if adobeMagicTrailer {
			out = append(out, []byte(xmpXML)...)
			// Standard Adobe XMP GIF Magic Trailer (258 bytes: 0x01, 0xFF..0x01, 0x00, 0x00).
			out = append(out, 0x01)
			for i := 255; i >= 1; i-- {
				out = append(out, byte(i))
			}
			out = append(out, 0x00, 0x00)
		} else {
			for rem := []byte(xmpXML); len(rem) > 0; {
				n := len(rem)
				if n > 255 {
					n = 255
				}
				out = append(out, byte(n))
				out = append(out, rem[:n]...)
				rem = rem[n:]
			}
			out = append(out, 0x00)
		}
	}

	out = append(out, 0x3b)
	return out
}

func TestStripMetadataJPEGStripsSensitiveMetadataAndPreservesICCAndPixels(t *testing.T) {
	baseJPEG := testJPEGBytes(t, 24, 16)
	wantImg, err := jpeg.Decode(bytes.NewReader(baseJPEG))
	if err != nil {
		t.Fatal(err)
	}

	jfifSeg := buildJPEGSegment(0xe0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"))
	exifSeg := buildJPEGSegment(0xe1, buildRichEXIFPayload(binary.LittleEndian, 1, "SecretMake", "SecretModel-9000", true))
	xmpSeg := buildJPEGSegment(0xe1, []byte("http://ns.adobe.com/xap/1.0/\x00<x:xmpmeta>SECRET-XMP-AUTHOR</x:xmpmeta>"))
	iccSeg := buildJPEGSegment(0xe2, []byte("ICC_PROFILE\x00\x01\x01FAKE-ICC-PROFILE-BYTES"))
	mpfSeg := buildJPEGSegment(0xe2, []byte("MPF\x00SECRET-MPF-THUMBNAIL"))
	app3Seg := buildJPEGSegment(0xe3, []byte("SECRET-APP3-META"))
	duckySeg := buildJPEGSegment(0xec, []byte("Ducky\x00SECRET-DUCKY"))
	iptcSeg := buildJPEGSegment(0xed, []byte("Photoshop 3.0\x00SECRET-IPTC-COPYRIGHT"))
	adobeSeg := buildJPEGSegment(0xee, []byte("Adobe\x00\x64\x00\x00\x00\x00\x00"))
	comSeg := buildJPEGSegment(0xfe, []byte("SECRET-JPEG-COMMENT"))
	// Prepend fill bytes (0xFF 0xFF) before COM segment to verify fill-byte handling.
	comWithFill := append([]byte{0xff, 0xff}, comSeg...)

	dirty := injectJPEGSegments(baseJPEG, jfifSeg, exifSeg, xmpSeg, iccSeg, mpfSeg, app3Seg, duckySeg, iptcSeg, adobeSeg, comWithFill)

	stripped, err := StripMetadata(dirty, "jpeg")
	if err != nil {
		t.Fatalf("StripMetadata(jpeg) error = %v", err)
	}

	for _, secret := range [][]byte{
		[]byte("Exif\x00\x00"),
		[]byte("SecretMake"),
		[]byte("SecretModel-9000"),
		[]byte("GPS-SECRET"),
		[]byte("SECRET-XMP-AUTHOR"),
		[]byte("SECRET-MPF-THUMBNAIL"),
		[]byte("SECRET-APP3-META"),
		[]byte("SECRET-DUCKY"),
		[]byte("SECRET-IPTC-COPYRIGHT"),
		[]byte("SECRET-JPEG-COMMENT"),
	} {
		if bytes.Contains(stripped, secret) {
			t.Fatalf("stripped JPEG still contains %q", secret)
		}
	}

	for _, kept := range [][]byte{
		[]byte("JFIF\x00"),
		[]byte("ICC_PROFILE\x00\x01\x01FAKE-ICC-PROFILE-BYTES"),
		[]byte("Adobe\x00"),
	} {
		if !bytes.Contains(stripped, kept) {
			t.Fatalf("stripped JPEG dropped required segment %q", kept)
		}
	}

	if !bytes.Equal(jpegScanFromSOS(t, stripped), jpegScanFromSOS(t, baseJPEG)) {
		t.Fatal("stripped JPEG modified entropy scan bytes")
	}

	gotImg, err := jpeg.Decode(bytes.NewReader(stripped))
	if err != nil {
		t.Fatalf("jpeg.Decode(stripped) error = %v", err)
	}
	assertImagesEqual(t, gotImg, wantImg)
}

func TestStripMetadataJPEGPreservesNonDefaultOrientationLosslessly(t *testing.T) {
	baseJPEG := testJPEGBytes(t, 20, 12)
	baseImg, err := jpeg.Decode(bytes.NewReader(baseJPEG))
	if err != nil {
		t.Fatal(err)
	}
	baseScan := jpegScanFromSOS(t, baseJPEG)

	tests := []struct {
		name        string
		order       binary.ByteOrder
		orientation uint16
		xmpFirst    bool
		wantW       int
		wantH       int
		transform   func(image.Image) image.Image
	}{
		{name: "LE orientation 6", order: binary.LittleEndian, orientation: 6, wantW: 12, wantH: 20, transform: func(img image.Image) image.Image { return imaging.Rotate270(img) }},
		{name: "LE orientation 8", order: binary.LittleEndian, orientation: 8, wantW: 12, wantH: 20, transform: func(img image.Image) image.Image { return imaging.Rotate90(img) }},
		{name: "BE orientation 3", order: binary.BigEndian, orientation: 3, wantW: 20, wantH: 12, transform: func(img image.Image) image.Image { return imaging.Rotate180(img) }},
		{name: "XMP APP1 before EXIF APP1 orientation 6", order: binary.LittleEndian, orientation: 6, xmpFirst: true, wantW: 12, wantH: 20, transform: func(img image.Image) image.Image { return imaging.Rotate270(img) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			xmpSeg := buildJPEGSegment(0xe1, []byte("http://ns.adobe.com/xap/1.0/\x00<x:xmpmeta>SECRET-XMP</x:xmpmeta>"))
			exifSeg := buildJPEGSegment(0xe1, buildRichEXIFPayload(tt.order, tt.orientation, "CameraCo", "PhonePro", true))
			iptcSeg := buildJPEGSegment(0xed, []byte("Photoshop 3.0\x00SECRET-IPTC"))
			comSeg := buildJPEGSegment(0xfe, []byte("SECRET-COMMENT"))

			var dirty []byte
			if tt.xmpFirst {
				dirty = injectJPEGSegments(baseJPEG, xmpSeg, exifSeg, iptcSeg, comSeg)
			} else {
				dirty = injectJPEGSegments(baseJPEG, exifSeg, xmpSeg, iptcSeg, comSeg)
			}

			wantOriented := tt.transform(baseImg)
			if !tt.xmpFirst {
				dirtyOriented, err := imaging.Decode(bytes.NewReader(dirty), imaging.AutoOrientation(true))
				if err != nil {
					t.Fatalf("decode dirty oriented JPEG: %v", err)
				}
				assertImagesEqual(t, dirtyOriented, wantOriented)
			}

			stripped, err := StripMetadata(dirty, "jpeg")
			if err != nil {
				t.Fatalf("StripMetadata() error = %v", err)
			}

			for _, secret := range [][]byte{
				[]byte("CameraCo"),
				[]byte("PhonePro"),
				[]byte("GPS-SECRET"),
				[]byte("SECRET-XMP"),
				[]byte("SECRET-IPTC"),
				[]byte("SECRET-COMMENT"),
			} {
				if bytes.Contains(stripped, secret) {
					t.Fatalf("stripped JPEG still contains %q", secret)
				}
			}

			wantPrefix := append([]byte{0xff, 0xd8}, buildJPEGOrientationAPP1(tt.orientation)...)
			if !bytes.HasPrefix(stripped, wantPrefix) {
				t.Fatal("stripped JPEG does not start with SOI + minimal synthesized orientation APP1")
			}
			if !bytes.Equal(jpegScanFromSOS(t, stripped), baseScan) {
				t.Fatal("stripped JPEG modified entropy scan bytes")
			}

			gotOriented, err := imaging.Decode(bytes.NewReader(stripped), imaging.AutoOrientation(true))
			if err != nil {
				t.Fatalf("decode stripped oriented JPEG: %v", err)
			}
			if gotOriented.Bounds().Dx() != tt.wantW || gotOriented.Bounds().Dy() != tt.wantH {
				t.Fatalf("oriented size = %dx%d, want %dx%d", gotOriented.Bounds().Dx(), gotOriented.Bounds().Dy(), tt.wantW, tt.wantH)
			}
			assertImagesEqual(t, gotOriented, wantOriented)
		})
	}
}

func TestStripMetadataPNGStripsAncillaryMetadataAndTrailingBytes(t *testing.T) {
	basePNG, wantImg := testPNGBytes(t)

	dirty := injectPNGChunks(
		basePNG,
		buildPNGChunk("iCCP", []byte("sRGB\x00\x00\x78\x9c\x03\x00\x00\x00\x00\x01")),
		buildPNGChunk("sRGB", []byte{0}),
		buildPNGChunk("pHYs", []byte{0, 0, 0x0b, 0x13, 0, 0, 0x0b, 0x13, 1}),
		buildPNGChunk("eXIf", []byte("II*\x00SECRET-PNG-EXIF")),
		buildPNGChunk("tEXt", []byte("Author\x00SECRET-TEXT-AUTHOR")),
		buildPNGChunk("zTXt", []byte("Description\x00\x00SECRET-ZTXT")),
		buildPNGChunk("iTXt", []byte("XML:com.adobe.xmp\x00\x00\x00\x00\x00SECRET-PNG-XMP")),
		buildPNGChunk("tIME", []byte{0x07, 0xea, 12, 13, 10, 0, 0}),
	)
	dirty = append(dirty, []byte("TRAILING-BYTES-AFTER-IEND")...)

	stripped, err := StripMetadata(dirty, "png")
	if err != nil {
		t.Fatalf("StripMetadata(png) error = %v", err)
	}

	for _, secret := range [][]byte{
		[]byte("SECRET-PNG-EXIF"),
		[]byte("SECRET-TEXT-AUTHOR"),
		[]byte("SECRET-ZTXT"),
		[]byte("SECRET-PNG-XMP"),
		[]byte("TRAILING-BYTES-AFTER-IEND"),
	} {
		if bytes.Contains(stripped, secret) {
			t.Fatalf("stripped PNG still contains %q", secret)
		}
	}

	types := pngChunkTypes(t, stripped)
	hasType := func(want string) bool {
		for _, typ := range types {
			if typ == want {
				return true
			}
		}
		return false
	}
	for _, strippedType := range []string{"eXIf", "tEXt", "zTXt", "iTXt", "tIME"} {
		if hasType(strippedType) {
			t.Fatalf("stripped PNG still has chunk %q", strippedType)
		}
	}
	for _, keptType := range []string{"IHDR", "iCCP", "sRGB", "pHYs", "IDAT", "IEND"} {
		if !hasType(keptType) {
			t.Fatalf("stripped PNG missing preserved chunk %q", keptType)
		}
	}

	gotImg, err := png.Decode(bytes.NewReader(stripped))
	if err != nil {
		t.Fatalf("png.Decode(stripped) error = %v", err)
	}
	assertImagesEqual(t, gotImg, wantImg)
}

func TestStripMetadataWebPStaticAndAnimated(t *testing.T) {
	t.Run("static with ICCP EXIF XMP odd lengths", func(t *testing.T) {
		baseWebP := testStaticWebPBytes(t, 24, 18)
		wantImg, err := webp.Decode(bytes.NewReader(baseWebP))
		if err != nil {
			t.Fatal(err)
		}
		iccpPayload := []byte("ICC-DATA-ODD!") // 13 bytes (odd)
		exifPayload := []byte("SECRET-WEBP-EXIF!")
		xmpPayload := []byte("<x:xmpmeta>SECRET-WEBP-XMP</x:xmpmeta>")

		dirty := injectWebPMetadata(t, baseWebP, exifPayload, xmpPayload, iccpPayload)
		stripped, err := StripMetadata(dirty, "webp")
		if err != nil {
			t.Fatalf("StripMetadata(static webp) error = %v", err)
		}

		if webPHasChunk(stripped, "EXIF") || webPHasChunk(stripped, "XMP ") {
			t.Fatal("stripped WebP still has EXIF or XMP chunk")
		}
		if !webPHasChunk(stripped, "ICCP") {
			t.Fatal("stripped WebP dropped ICCP chunk")
		}
		if bytes.Contains(stripped, []byte("SECRET-WEBP-EXIF")) || bytes.Contains(stripped, []byte("SECRET-WEBP-XMP")) {
			t.Fatal("stripped WebP still contains secret EXIF/XMP bytes")
		}
		chunks, err := riffChunks(stripped[12:])
		if err != nil {
			t.Fatalf("riffChunks(stripped) error = %v", err)
		}
		if len(chunks) == 0 || chunks[0].kind != "VP8X" {
			t.Fatalf("expected VP8X chunk first, got %v", chunks)
		}
		if chunks[0].data[0]&0x0c != 0 {
			t.Fatalf("VP8X flags = 0x%02x, EXIF/XMP bits must be cleared", chunks[0].data[0])
		}
		if chunks[0].data[0]&0x20 == 0 {
			t.Fatalf("VP8X flags = 0x%02x, ICCP bit should remain set", chunks[0].data[0])
		}

		w, h, animated, err := inspectWebP(stripped)
		if err != nil || w != 24 || h != 18 || animated {
			t.Fatalf("inspectWebP(stripped) = %dx%d animated=%v err=%v", w, h, animated, err)
		}
		gotImg, err := webp.Decode(bytes.NewReader(stripped))
		if err != nil {
			t.Fatalf("webp.Decode(stripped) error = %v", err)
		}
		assertImagesEqual(t, gotImg, wantImg)
	})

	t.Run("static with VP8X EXIF/XMP only", func(t *testing.T) {
		baseWebP := testStaticWebPBytes(t, 16, 16)
		wantImg, err := webp.Decode(bytes.NewReader(baseWebP))
		if err != nil {
			t.Fatal(err)
		}
		dirty := injectWebPMetadata(t, baseWebP, []byte("EXIF-ONLY"), []byte("XMP-ONLY"), nil)
		stripped, err := StripMetadata(dirty, "webp")
		if err != nil {
			t.Fatalf("StripMetadata() error = %v", err)
		}
		if webPHasChunk(stripped, "EXIF") || webPHasChunk(stripped, "XMP ") {
			t.Fatal("EXIF/XMP chunks not stripped")
		}
		if _, _, _, err := inspectWebP(stripped); err != nil {
			t.Fatalf("inspectWebP() error = %v", err)
		}
		gotImg, err := webp.Decode(bytes.NewReader(stripped))
		if err != nil {
			t.Fatalf("webp.Decode() error = %v", err)
		}
		assertImagesEqual(t, gotImg, wantImg)
	})

	t.Run("animated webp with EXIF and XMP", func(t *testing.T) {
		baseAnim, err := os.ReadFile("testdata/animated.webp")
		if err != nil {
			t.Fatal(err)
		}
		dirty := injectWebPMetadata(t, baseAnim, []byte("ANIM-SECRET-EXIF"), []byte("ANIM-SECRET-XMP"), nil)

		stripped, err := StripMetadata(dirty, "webp")
		if err != nil {
			t.Fatalf("StripMetadata(animated webp) error = %v", err)
		}
		if webPHasChunk(stripped, "EXIF") || webPHasChunk(stripped, "XMP ") {
			t.Fatal("stripped animated WebP still contains EXIF or XMP chunk")
		}
		if bytes.Contains(stripped, []byte("ANIM-SECRET-EXIF")) || bytes.Contains(stripped, []byte("ANIM-SECRET-XMP")) {
			t.Fatal("stripped animated WebP still contains secret bytes")
		}
		w, h, animated, err := inspectWebP(stripped)
		if err != nil || w != 16 || h != 16 || !animated {
			t.Fatalf("inspectWebP(stripped animated) = %dx%d animated=%v err=%v", w, h, animated, err)
		}
		if !bytes.Equal(stripped, baseAnim) {
			t.Fatal("stripped animated WebP should match clean animated WebP bytes")
		}
	})
}

func TestStripMetadataGIFStaticAndAnimated(t *testing.T) {
	tests := []struct {
		name              string
		base              func(t *testing.T) []byte
		adobeMagicTrailer bool
		wantFrames        int
	}{
		{name: "static standard sub-blocks", base: testGIFBytes, adobeMagicTrailer: false, wantFrames: 1},
		{name: "animated standard sub-blocks", base: testAnimatedGIFBytes, adobeMagicTrailer: false, wantFrames: 2},
		{name: "animated Adobe Magic Trailer XMP", base: testAnimatedGIFBytes, adobeMagicTrailer: true, wantFrames: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseGIF := tt.base(t)
			wantAll, err := gif.DecodeAll(bytes.NewReader(baseGIF))
			if err != nil {
				t.Fatal(err)
			}

			dirty := injectGIFMetadata(
				t,
				baseGIF,
				"SECRET-GIF-COMMENT-BY-USER",
				`<x:xmpmeta xmlns:x="adobe:ns:meta/">SECRET-GIF-XMP-LOCATION</x:xmpmeta>`,
				tt.adobeMagicTrailer,
			)
			// Verify dirty GIF is valid to stdlib decoder before stripping.
			if _, err := gif.DecodeAll(bytes.NewReader(dirty)); err != nil {
				t.Fatalf("gif.DecodeAll(dirty) error = %v", err)
			}

			stripped, err := StripMetadata(dirty, "gif")
			if err != nil {
				t.Fatalf("StripMetadata(gif) error = %v", err)
			}

			for _, secret := range [][]byte{
				[]byte("SECRET-GIF-COMMENT"),
				[]byte("SECRET-GIF-XMP-LOCATION"),
				[]byte("XMP DataXMP"),
			} {
				if bytes.Contains(stripped, secret) {
					t.Fatalf("stripped GIF still contains %q", secret)
				}
			}

			if tt.wantFrames > 1 && !bytes.Contains(stripped, []byte("NETSCAPE2.0")) {
				t.Fatal("stripped animated GIF dropped NETSCAPE2.0 extension")
			}

			gotAll, err := gif.DecodeAll(bytes.NewReader(stripped))
			if err != nil {
				t.Fatalf("gif.DecodeAll(stripped) error = %v", err)
			}
			if len(gotAll.Image) != tt.wantFrames || gotAll.LoopCount != wantAll.LoopCount {
				t.Fatalf("decoded GIF frames=%d loop=%d, want frames=%d loop=%d",
					len(gotAll.Image), gotAll.LoopCount, tt.wantFrames, wantAll.LoopCount)
			}
			for i := range wantAll.Image {
				if gotAll.Delay[i] != wantAll.Delay[i] {
					t.Fatalf("frame %d delay = %d, want %d", i, gotAll.Delay[i], wantAll.Delay[i])
				}
				assertImagesEqual(t, gotAll.Image[i], wantAll.Image[i])
			}
		})
	}
}

func TestStripMetadataRejectsMalformedInputsFailClosed(t *testing.T) {
	baseJPEG := testJPEGBytes(t, 8, 8)
	basePNG, _ := testPNGBytes(t)
	baseWebP := testStaticWebPBytes(t, 8, 8)
	baseGIF := testGIFBytes(t)

	cases := []struct {
		name   string
		format string
		data   []byte
	}{
		{name: "unsupported format", format: "svg", data: []byte("<svg/>")},
		{name: "jpeg bad soi", format: "jpeg", data: []byte{0x00, 0x00, 0xff, 0xd9}},
		{name: "jpeg truncated segment", format: "jpeg", data: []byte{0xff, 0xd8, 0xff, 0xe1, 0x00, 0x40, 0x01}},
		{name: "jpeg eoi before sos", format: "jpeg", data: []byte{0xff, 0xd8, 0xff, 0xd9}},
		{name: "jpeg non-marker byte", format: "jpeg", data: []byte{0xff, 0xd8, 0x12, 0x34}},
		{name: "jpeg bad length < 2", format: "jpeg", data: []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x01}},
		{name: "png bad sig", format: "png", data: []byte("not a png")},
		{name: "png truncated", format: "png", data: basePNG[:len(basePNG)-5]},
		{name: "png missing iend", format: "png", data: basePNG[:len(basePNG)-12]},
		{name: "webp truncated", format: "webp", data: baseWebP[:len(baseWebP)-2]},
		{name: "webp vp8x only", format: "webp", data: testWebPVP8XBytes(16, 16)},
		{name: "gif bad header", format: "gif", data: []byte("GIF99a1234567890")},
		{name: "gif truncated image data", format: "gif", data: baseGIF[:len(baseGIF)-2]},
		{name: "gif without image", format: "gif", data: []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")},
		{name: "gif truncated", format: "gif", data: baseGIF[:20]},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := StripMetadata(tc.data, tc.format); !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("StripMetadata(%s) error = %v, want ErrUnsupportedFormat", tc.name, err)
			}
		})
	}

	// Malformed TIFF offsets inside APP1 must not panic and must still strip APP1 cleanly.
	malformedTIFFs := [][]byte{
		append([]byte("Exif\x00\x00II*\x00"), 0xff, 0xff, 0xff, 0xff),                       // huge IFD0 offset
		append([]byte("Exif\x00\x00II*\x00\x08\x00\x00\x00"), 0xff, 0xff, 0x12, 0x01),       // huge entry count on truncated buffer
		append([]byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08"), 0x00, 0x01, 0x01, 0x12, 0x00), // truncated entry
	}
	for i, tiffPayload := range malformedTIFFs {
		dirty := injectJPEGSegments(baseJPEG, buildJPEGSegment(0xe1, tiffPayload))
		stripped, err := StripMetadata(dirty, "jpeg")
		if err != nil {
			t.Fatalf("malformed TIFF case %d error = %v", i, err)
		}
		if bytes.Contains(stripped, []byte("Exif\x00\x00")) {
			t.Fatalf("malformed TIFF case %d retained Exif header", i)
		}
		if !bytes.Equal(stripped, baseJPEG) {
			t.Fatalf("malformed TIFF case %d did not match clean base JPEG", i)
		}
	}
}

func TestProcessImageStripsMetadataAcrossAllRetentionPaths(t *testing.T) {
	svc := &ImageService{}

	dirtyJPEG := injectJPEGSegments(
		testJPEGBytes(t, 40, 24),
		buildJPEGSegment(0xe1, buildRichEXIFPayload(binary.LittleEndian, 8, "SecretCamera", "ModelZ", true)),
		buildJPEGSegment(0xe1, []byte("http://ns.adobe.com/xap/1.0/\x00<x:xmpmeta>SECRET-XMP-TAG</x:xmpmeta>")),
		buildJPEGSegment(0xed, []byte("Photoshop 3.0\x00SECRET-IPTC-TAG")),
		buildJPEGSegment(0xfe, []byte("SECRET-COM-TAG")),
	)
	dirtyPNGBase, _ := testPNGBytes(t)
	dirtyPNG := injectPNGChunks(
		dirtyPNGBase,
		buildPNGChunk("eXIf", []byte("II*\x00SECRET-PNG-EXIF")),
		buildPNGChunk("tEXt", []byte("GPS\x00SECRET-PNG-TEXT")),
		buildPNGChunk("iTXt", []byte("XML:com.adobe.xmp\x00\x00\x00\x00\x00SECRET-PNG-XMP")),
	)
	dirtyStaticWebP := injectWebPMetadata(t, testStaticWebPBytes(t, 32, 32), []byte("SECRET-WEBP-EXIF"), []byte("SECRET-WEBP-XMP"), nil)
	baseAnimWebP, err := os.ReadFile("testdata/animated.webp")
	if err != nil {
		t.Fatal(err)
	}
	dirtyAnimWebP := injectWebPMetadata(t, baseAnimWebP, []byte("SECRET-ANIM-EXIF"), []byte("SECRET-ANIM-XMP"), nil)
	dirtyAnimGIF := injectGIFMetadata(t, testAnimatedGIFBytes(t), "SECRET-GIF-COMMENT", "<x:xmpmeta>SECRET-GIF-XMP</x:xmpmeta>", true)

	tests := []struct {
		name       string
		fileName   string
		mime       string
		data       []byte
		setting    models.Settings
		wantFormat string
		wantW      int
		wantH      int
		secrets    [][]byte
	}{
		{
			name:       "OriginalImage JPEG with GPS/XMP/Orientation=8",
			fileName:   "photo.jpg",
			mime:       "image/jpeg",
			data:       dirtyJPEG,
			setting:    models.Settings{OriginalImage: true, SaveWebp: true},
			wantFormat: "jpeg",
			wantW:      24,
			wantH:      40,
			secrets:    [][]byte{[]byte("SecretCamera"), []byte("GPS-SECRET"), []byte("SECRET-XMP-TAG"), []byte("SECRET-IPTC-TAG"), []byte("SECRET-COM-TAG")},
		},
		{
			name:       "SkipCompressFormat PNG",
			fileName:   "skip.png",
			mime:       "image/png",
			data:       dirtyPNG,
			setting:    models.Settings{SaveWebp: true, SkipCompressFormat: "png"},
			wantFormat: "png",
			wantW:      64,
			wantH:      64,
			secrets:    [][]byte{[]byte("SECRET-PNG-EXIF"), []byte("SECRET-PNG-TEXT"), []byte("SECRET-PNG-XMP")},
		},
		{
			name:       "SkipCompressFormat default static WebP",
			fileName:   "static.webp",
			mime:       "image/webp",
			data:       dirtyStaticWebP,
			setting:    models.Settings{SaveWebp: true},
			wantFormat: "webp",
			wantW:      32,
			wantH:      32,
			secrets:    [][]byte{[]byte("SECRET-WEBP-EXIF"), []byte("SECRET-WEBP-XMP")},
		},
		{
			name:       "SkipCompressFormat default animated GIF",
			fileName:   "anim.gif",
			mime:       "image/gif",
			data:       dirtyAnimGIF,
			setting:    models.Settings{SaveWebp: true},
			wantFormat: "gif",
			wantW:      16,
			wantH:      16,
			secrets:    [][]byte{[]byte("SECRET-GIF-COMMENT"), []byte("SECRET-GIF-XMP"), []byte("XMP DataXMP")},
		},
		{
			name:       "SaveWebp disabled JPEG",
			fileName:   "nowebp.jpg",
			mime:       "image/jpeg",
			data:       dirtyJPEG,
			setting:    models.Settings{SaveWebp: false},
			wantFormat: "jpeg",
			wantW:      24,
			wantH:      40,
			secrets:    [][]byte{[]byte("SecretCamera"), []byte("GPS-SECRET"), []byte("SECRET-XMP-TAG"), []byte("SECRET-IPTC-TAG"), []byte("SECRET-COM-TAG")},
		},
		{
			name:       "WebP savings too small PNG",
			fileName:   "small.png",
			mime:       "image/png",
			data:       dirtyPNG,
			setting:    models.Settings{SaveWebp: true, MainImageQuality: 90},
			wantFormat: "png",
			wantW:      64,
			wantH:      64,
			secrets:    [][]byte{[]byte("SECRET-PNG-EXIF"), []byte("SECRET-PNG-TEXT"), []byte("SECRET-PNG-XMP")},
		},
		{
			name:       "WebP savings too small JPEG",
			fileName:   "small.jpg",
			mime:       "image/jpeg",
			data:       dirtyJPEG,
			setting:    models.Settings{SaveWebp: true, MainImageQuality: 90},
			wantFormat: "jpeg",
			wantW:      24,
			wantH:      40,
			secrets:    [][]byte{[]byte("SecretCamera"), []byte("GPS-SECRET"), []byte("SECRET-XMP-TAG"), []byte("SECRET-IPTC-TAG"), []byte("SECRET-COM-TAG")},
		},
		{
			name:       "Animated WebP",
			fileName:   "anim.webp",
			mime:       "image/webp",
			data:       dirtyAnimWebP,
			setting:    models.Settings{SaveWebp: true},
			wantFormat: "webp",
			wantW:      16,
			wantH:      16,
			secrets:    [][]byte{[]byte("SECRET-ANIM-EXIF"), []byte("SECRET-ANIM-XMP")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.setting.AllowedTypes = allImageTypes
			tt.setting.StripMetadata = true
			processed, err := svc.ProcessImage(
				readSeekCloser{bytes.NewReader(tt.data)},
				testHeader(tt.fileName, tt.mime, len(tt.data)),
				tt.setting,
				1,
			)
			if err != nil {
				t.Fatalf("ProcessImage() error = %v", err)
			}
			if processed.Format != tt.wantFormat {
				t.Fatalf("format = %q, want %q", processed.Format, tt.wantFormat)
			}
			if processed.Width != tt.wantW || processed.Height != tt.wantH {
				t.Fatalf("size = %dx%d, want %dx%d", processed.Width, processed.Height, tt.wantW, tt.wantH)
			}
			if processed.ContentHash != HashBytes(processed.CompressedBytes) {
				t.Fatal("ContentHash does not match HashBytes(CompressedBytes)")
			}
			for _, secret := range tt.secrets {
				if bytes.Contains(processed.CompressedBytes, secret) {
					t.Fatalf("ProcessedBytes leaked secret %q", secret)
				}
			}

			tt.setting.StripMetadata = false
			kept, err := svc.ProcessImage(bytes.NewReader(tt.data), testHeader(tt.fileName, tt.mime, len(tt.data)), tt.setting, 1)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(kept.CompressedBytes, tt.data) || kept.ContentHash != HashBytes(tt.data) {
				t.Fatal("stored bytes differ from the upload with metadata stripping off")
			}
		})
	}
}
