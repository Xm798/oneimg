package images

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"mime/multipart"
	"net/textproto"
	"os"
	"regexp"
	"testing"

	"github.com/chai2010/webp"
	"github.com/disintegration/imaging"

	"oneimg/backend/models"
)

const allImageTypes = "image/jpeg,image/png,image/gif,image/webp"

type readSeekCloser struct {
	*bytes.Reader
}

func (r readSeekCloser) Close() error {
	return nil
}

var _ multipart.File = readSeekCloser{}

func testPNGBytes(t *testing.T) ([]byte, image.Image) {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{
				R: uint8((x*y + y) % 255),
				G: uint8((x*3 + y*5) % 255),
				B: uint8((x*7 + y*11) % 255),
				A: 255,
			})
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return buf.Bytes(), img
}

func testLargePNGBytes(t *testing.T) ([]byte, image.Image) {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, 512, 512))
	for y := 0; y < 512; y++ {
		for x := 0; x < 512; x++ {
			img.Set(x, y, color.RGBA{
				R: uint8((x*y + y) % 255),
				G: uint8((x*3 + y*5) % 255),
				B: uint8((x*7 + y*11) % 255),
				A: 255,
			})
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return buf.Bytes(), img
}

func testJPEGBytes(t *testing.T, width, height int) []byte {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x*17 + y*29 + x*y) % 256),
				G: uint8((x*43 + y*11 + x*y*3) % 256),
				B: uint8((x*7 + y*53 + x*y*5) % 256),
				A: 255,
			})
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatalf("jpeg.Encode() error = %v", err)
	}
	return buf.Bytes()
}

func addJPEGOrientation(t *testing.T, data []byte, orientation uint16) []byte {
	t.Helper()
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		t.Fatal("test image is not a JPEG")
	}

	var exif bytes.Buffer
	exif.WriteString("Exif\x00\x00II")
	_ = binary.Write(&exif, binary.LittleEndian, uint16(42))
	_ = binary.Write(&exif, binary.LittleEndian, uint32(8))
	_ = binary.Write(&exif, binary.LittleEndian, uint16(1))
	_ = binary.Write(&exif, binary.LittleEndian, uint16(0x0112))
	_ = binary.Write(&exif, binary.LittleEndian, uint16(3))
	_ = binary.Write(&exif, binary.LittleEndian, uint32(1))
	_ = binary.Write(&exif, binary.LittleEndian, orientation)
	_ = binary.Write(&exif, binary.LittleEndian, uint16(0))
	_ = binary.Write(&exif, binary.LittleEndian, uint32(0))

	result := make([]byte, 0, len(data)+exif.Len()+4)
	result = append(result, data[:2]...)
	result = append(result, 0xff, 0xe1)
	segmentLength := uint16(exif.Len() + 2)
	result = append(result, byte(segmentLength>>8), byte(segmentLength))
	result = append(result, exif.Bytes()...)
	result = append(result, data[2:]...)
	return result
}

func assertImagesEqual(t *testing.T, got, want image.Image) {
	t.Helper()
	if got.Bounds() != want.Bounds() {
		t.Fatalf("image bounds = %v, want %v", got.Bounds(), want.Bounds())
	}
	for y := got.Bounds().Min.Y; y < got.Bounds().Max.Y; y++ {
		for x := got.Bounds().Min.X; x < got.Bounds().Max.X; x++ {
			gotR, gotG, gotB, gotA := got.At(x, y).RGBA()
			wantR, wantG, wantB, wantA := want.At(x, y).RGBA()
			if gotR != wantR || gotG != wantG || gotB != wantB || gotA != wantA {
				t.Fatalf("pixel (%d,%d) = (%d,%d,%d,%d), want (%d,%d,%d,%d)",
					x, y, gotR, gotG, gotB, gotA, wantR, wantG, wantB, wantA)
			}
		}
	}
}

func webPHasChunk(data []byte, chunkType string) bool {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return false
	}
	for offset := 12; offset+8 <= len(data); {
		size := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		if string(data[offset:offset+4]) == chunkType {
			return true
		}
		offset += 8 + size
		if size%2 == 1 {
			offset++
		}
		if offset > len(data) {
			return false
		}
	}
	return false
}

func testGIFBytes(t *testing.T) []byte {
	t.Helper()

	img := image.NewPaletted(image.Rect(0, 0, 32, 32), []color.Color{
		color.RGBA{0, 0, 0, 255},
		color.RGBA{255, 255, 255, 255},
	})
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			if (x+y)%2 == 0 {
				img.SetColorIndex(x, y, 1)
			}
		}
	}

	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("gif.Encode() error = %v", err)
	}
	return buf.Bytes()
}

func testWebPVP8XBytes(width, height int) []byte {
	payload := make([]byte, 10)
	w := width - 1
	h := height - 1
	payload[4] = byte(w)
	payload[5] = byte(w >> 8)
	payload[6] = byte(w >> 16)
	payload[7] = byte(h)
	payload[8] = byte(h >> 8)
	payload[9] = byte(h >> 16)

	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4+8+len(payload)))
	buf.WriteString("WEBP")
	buf.WriteString("VP8X")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(payload)))
	buf.Write(payload)
	return buf.Bytes()
}

func testHeader(fileName, mimeType string, size int) *multipart.FileHeader {
	return &multipart.FileHeader{
		Filename: fileName,
		Size:     int64(size),
		Header: textproto.MIMEHeader{
			"Content-Type": []string{mimeType},
		},
	}
}

func TestDecodeImageAppliesJPEGEXIFOrientation(t *testing.T) {
	svc := &ImageService{}
	jpegBytes := testJPEGBytes(t, 11, 7)
	base, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		orientation uint16
		transform   func(image.Image) image.Image
	}{
		{name: "normal", orientation: 1, transform: func(img image.Image) image.Image { return img }},
		{name: "flip horizontal", orientation: 2, transform: func(img image.Image) image.Image { return imaging.FlipH(img) }},
		{name: "rotate 180", orientation: 3, transform: func(img image.Image) image.Image { return imaging.Rotate180(img) }},
		{name: "flip vertical", orientation: 4, transform: func(img image.Image) image.Image { return imaging.FlipV(img) }},
		{name: "transpose", orientation: 5, transform: func(img image.Image) image.Image { return imaging.Transpose(img) }},
		{name: "rotate 270", orientation: 6, transform: func(img image.Image) image.Image { return imaging.Rotate270(img) }},
		{name: "transverse", orientation: 7, transform: func(img image.Image) image.Image { return imaging.Transverse(img) }},
		{name: "rotate 90", orientation: 8, transform: func(img image.Image) image.Image { return imaging.Rotate90(img) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, format, err := svc.decodeBytes(addJPEGOrientation(t, jpegBytes, tt.orientation))
			if err != nil {
				t.Fatalf("decodeBytes() error = %v", err)
			}
			if format != "jpeg" {
				t.Fatalf("decodeBytes() format = %q, want jpeg", format)
			}
			assertImagesEqual(t, got, tt.transform(base))
		})
	}
}

func TestDecodeImageIgnoresMissingOrInvalidJPEGOrientation(t *testing.T) {
	svc := &ImageService{}
	jpegBytes := testJPEGBytes(t, 11, 7)
	base, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		data []byte
	}{
		{name: "missing", data: jpegBytes},
		{name: "invalid value", data: addJPEGOrientation(t, jpegBytes, 9)},
		{name: "malformed exif", data: func() []byte {
			data := addJPEGOrientation(t, jpegBytes, 8)
			data[12] = 'X'
			return data
		}()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, format, err := svc.decodeBytes(tt.data)
			if err != nil {
				t.Fatalf("decodeBytes() error = %v", err)
			}
			if format != "jpeg" {
				t.Fatalf("decodeBytes() format = %q, want jpeg", format)
			}
			assertImagesEqual(t, got, base)
		})
	}
}

func TestProcessImageAppliesJPEGOrientationBeforeWebPEncoding(t *testing.T) {
	svc := &ImageService{}
	fileBytes := addJPEGOrientation(t, testJPEGBytes(t, 600, 400), 8)
	header := testHeader("oriented.jpg", "image/jpeg", len(fileBytes))

	processed, err := svc.ProcessImage(readSeekCloser{bytes.NewReader(fileBytes)}, header, models.Settings{
		AllowedTypes:     allImageTypes,
		SaveWebp:         true,
		Thumbnail:        true,
		MainImageQuality: 10,
	}, 1)
	if err != nil {
		t.Fatalf("ProcessImage() error = %v", err)
	}
	if processed.Format != "webp" || processed.MimeType != "image/webp" {
		t.Fatalf("ProcessImage() format/mime = %q/%q, want webp/image/webp", processed.Format, processed.MimeType)
	}
	if processed.Width != 400 || processed.Height != 600 {
		t.Fatalf("ProcessImage() size = %dx%d, want 400x600", processed.Width, processed.Height)
	}
	mainImage, err := webp.Decode(bytes.NewReader(processed.CompressedBytes))
	if err != nil {
		t.Fatalf("decode main WebP: %v", err)
	}
	if got := mainImage.Bounds().Size(); got.X != 400 || got.Y != 600 {
		t.Fatalf("main WebP size = %dx%d, want 400x600", got.X, got.Y)
	}
	if webPHasChunk(processed.CompressedBytes, "EXIF") {
		t.Fatal("main WebP should not retain EXIF after pixel orientation is normalized")
	}
	thumbnail, err := webp.Decode(bytes.NewReader(processed.ThumbnailBytes))
	if err != nil {
		t.Fatalf("decode thumbnail WebP: %v", err)
	}
	if got := thumbnail.Bounds().Size(); got.X != 200 || got.Y != 300 {
		t.Fatalf("thumbnail size = %dx%d, want 200x300", got.X, got.Y)
	}
}

func TestProcessImageOriginalJPEGPreservesBytesButUsesVisualOrientation(t *testing.T) {
	svc := &ImageService{}
	baseJPEG := testJPEGBytes(t, 600, 400)
	fileBytes := addJPEGOrientation(t, baseJPEG, 8)
	header := testHeader("oriented.jpg", "image/jpeg", len(fileBytes))

	processed, err := svc.ProcessImage(readSeekCloser{bytes.NewReader(fileBytes)}, header, models.Settings{
		AllowedTypes:  allImageTypes,
		OriginalImage: true,
		StripMetadata: true,
		SaveWebp:      true,
		Thumbnail:     true,
	}, 1)
	if err != nil {
		t.Fatalf("ProcessImage() error = %v", err)
	}
	if !bytes.Contains(processed.CompressedBytes, []byte("Exif\x00\x00")) {
		t.Fatal("preserved rotated original JPEG should retain minimal orientation EXIF")
	}
	wantImg, err := imaging.Decode(bytes.NewReader(fileBytes), imaging.AutoOrientation(true))
	if err != nil {
		t.Fatalf("decode original oriented JPEG: %v", err)
	}
	gotImg, err := imaging.Decode(bytes.NewReader(processed.CompressedBytes), imaging.AutoOrientation(true))
	if err != nil {
		t.Fatalf("decode processed oriented JPEG: %v", err)
	}
	assertImagesEqual(t, gotImg, wantImg)
	if processed.Width != 400 || processed.Height != 600 {
		t.Fatalf("ProcessImage() size = %dx%d, want visual size 400x600", processed.Width, processed.Height)
	}
	if processed.ContentHash != HashBytes(processed.CompressedBytes) {
		t.Fatal("ProcessImage() content hash should match stripped bytes")
	}
	thumbnail, err := webp.Decode(bytes.NewReader(processed.ThumbnailBytes))
	if err != nil {
		t.Fatalf("decode thumbnail WebP: %v", err)
	}
	if got := thumbnail.Bounds().Size(); got.X != 200 || got.Y != 300 {
		t.Fatalf("thumbnail size = %dx%d, want 200x300", got.X, got.Y)
	}

	// A clean JPEG without rotation (or Orientation=1) must not retain any Exif header at all.
	cleanOrient1 := addJPEGOrientation(t, baseJPEG, 1)
	cleanProcessed, err := svc.ProcessImage(
		readSeekCloser{bytes.NewReader(cleanOrient1)},
		testHeader("clean.jpg", "image/jpeg", len(cleanOrient1)),
		models.Settings{AllowedTypes: allImageTypes, OriginalImage: true, StripMetadata: true},
		1,
	)
	if err != nil {
		t.Fatalf("ProcessImage(orientation=1) error = %v", err)
	}
	if bytes.Contains(cleanProcessed.CompressedBytes, []byte("Exif\x00\x00")) {
		t.Fatal("orientation=1 JPEG should not retain Exif header")
	}
	if !bytes.Equal(cleanProcessed.CompressedBytes, baseJPEG) {
		t.Fatal("orientation=1 JPEG should match clean base JPEG losslessly")
	}
}

func TestInspectOriginalImageUsesVisualJPEGOrientation(t *testing.T) {
	svc := &ImageService{}
	fileBytes := addJPEGOrientation(t, testJPEGBytes(t, 600, 400), 8)

	info, err := svc.InspectOriginalImageContext(t.Context(), fileBytes)
	if err != nil {
		t.Fatalf("InspectOriginalImageContext() error = %v", err)
	}
	if info.Width != 400 || info.Height != 600 {
		t.Fatalf("InspectOriginalImageContext() size = %dx%d, want 400x600", info.Width, info.Height)
	}
	thumbnail, err := webp.Decode(bytes.NewReader(info.ThumbnailBytes))
	if err != nil {
		t.Fatalf("decode thumbnail WebP: %v", err)
	}
	if got := thumbnail.Bounds().Size(); got.X != 200 || got.Y != 300 {
		t.Fatalf("thumbnail size = %dx%d, want 200x300", got.X, got.Y)
	}
}

func TestProcessMainImageOriginalImageOverridesSaveWebP(t *testing.T) {
	svc := &ImageService{}
	fileBytes, img := testPNGBytes(t)

	gotBytes, gotFormat, gotMime, err := svc.processMainImage(fileBytes, image.Config{}, img, "png", "image/png", models.Settings{
		OriginalImage:    true,
		SaveWebp:         true,
		MainImageQuality: 60,
	})
	if err != nil {
		t.Fatalf("processMainImage() error = %v", err)
	}
	if !bytes.Equal(gotBytes, fileBytes) {
		t.Fatal("processMainImage() should keep original bytes when original_image is enabled")
	}
	if gotFormat != "png" || gotMime != "image/png" {
		t.Fatalf("processMainImage() format/mime = %q/%q, want png/image/png", gotFormat, gotMime)
	}
}

func TestProcessMainImageSkipCompressFormatKeepsOriginal(t *testing.T) {
	svc := &ImageService{}
	fileBytes, img := testPNGBytes(t)

	gotBytes, gotFormat, gotMime, err := svc.processMainImage(fileBytes, image.Config{}, img, "png", "image/png", models.Settings{
		SaveWebp:           true,
		MainImageQuality:   75,
		SkipCompressFormat: " PNG , image/svg+xml ",
	})
	if err != nil {
		t.Fatalf("processMainImage() error = %v", err)
	}
	if !bytes.Equal(gotBytes, fileBytes) {
		t.Fatal("processMainImage() should keep original bytes for skipped format")
	}
	if gotFormat != "png" || gotMime != "image/png" {
		t.Fatalf("processMainImage() format/mime = %q/%q, want png/image/png", gotFormat, gotMime)
	}
}

func TestProcessMainImageSaveWebPUsesConfiguredQualityAndSavingsThreshold(t *testing.T) {
	svc := &ImageService{}
	fileBytes, img := testLargePNGBytes(t)

	lowQuality, lowFormat, lowMime, err := svc.processMainImage(fileBytes, image.Config{}, img, "png", "image/png", models.Settings{
		SaveWebp:         true,
		MainImageQuality: 10,
	})
	if err != nil {
		t.Fatalf("processMainImage(low quality) error = %v", err)
	}
	highQuality, highFormat, highMime, err := svc.processMainImage(fileBytes, image.Config{}, img, "png", "image/png", models.Settings{
		SaveWebp:         true,
		MainImageQuality: 90,
	})
	if err != nil {
		t.Fatalf("processMainImage(high quality) error = %v", err)
	}

	if lowFormat != "webp" || lowMime != "image/webp" {
		t.Fatalf("processMainImage(low quality) format/mime = %q/%q, want webp/image/webp", lowFormat, lowMime)
	}
	if highFormat != "png" || highMime != "image/png" || !bytes.Equal(highQuality, fileBytes) {
		t.Fatalf("processMainImage(high quality) should retain PNG when savings are too small, got %q/%q", highFormat, highMime)
	}
	if bytes.Equal(lowQuality, fileBytes) {
		t.Fatal("processMainImage(low quality) should use the smaller WebP bytes")
	}
}

func TestShouldUseWebPRequiresRatioAndAbsoluteSavings(t *testing.T) {
	tests := []struct {
		name         string
		originalSize int
		encodedSize  int
		want         bool
	}{
		{name: "both thresholds", originalSize: 100_000, encodedSize: 60_000, want: true},
		{name: "ratio only", originalSize: 100_000, encodedSize: 75_000, want: false},
		{name: "bytes only", originalSize: 2_000_000, encodedSize: 1_960_000, want: false},
		{name: "same size", originalSize: 100_000, encodedSize: 100_000, want: false},
		{name: "larger", originalSize: 100_000, encodedSize: 110_000, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldUseWebP(make([]byte, tt.originalSize), make([]byte, tt.encodedSize)); got != tt.want {
				t.Fatalf("shouldUseWebP(%d, %d) = %v, want %v", tt.originalSize, tt.encodedSize, got, tt.want)
			}
		})
	}
}

func TestProcessMainImageDisabledWebPKeepsOriginal(t *testing.T) {
	svc := &ImageService{}
	fileBytes, img := testPNGBytes(t)

	gotBytes, gotFormat, gotMime, err := svc.processMainImage(
		fileBytes,
		image.Config{},
		img,
		"png",
		"image/png",
		models.Settings{AllowedTypes: allImageTypes, SaveWebp: false, MainImageQuality: 85},
	)
	if err != nil {
		t.Fatalf("processMainImage() error = %v", err)
	}
	if !bytes.Equal(gotBytes, fileBytes) || gotFormat != "png" || gotMime != "image/png" {
		t.Fatalf("processMainImage() = %q/%q (%d bytes), want original png (%d bytes)", gotFormat, gotMime, len(gotBytes), len(fileBytes))
	}
}

func TestConvertToWebPHandlesJPEGAndTransparentPNG(t *testing.T) {
	svc := &ImageService{}
	opaque := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			opaque.SetRGBA(x, y, color.RGBA{R: uint8(x * 7), G: uint8(y * 7), B: 120, A: 255})
		}
	}
	var jpegBuffer bytes.Buffer
	if err := jpeg.Encode(&jpegBuffer, opaque, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	jpegImage, err := jpeg.Decode(bytes.NewReader(jpegBuffer.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if encoded, err := svc.convertToWebP(jpegImage, 85); err != nil || len(encoded) == 0 {
		t.Fatalf("convert jpeg to webp = %d bytes, %v", len(encoded), err)
	}

	transparent := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	transparent.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 40, B: 20, A: 80})
	encoded, err := svc.convertToWebP(transparent, 85)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := webp.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, alpha := decoded.At(0, 0).RGBA()
	if alpha == 0 || alpha == 0xffff {
		t.Fatalf("transparent alpha was not preserved: %d", alpha)
	}
}

func TestShouldSkipCompressionSupportsMimeExtensionAndCase(t *testing.T) {
	svc := &ImageService{}

	if !svc.shouldSkipCompression("gif", "image/gif", "") {
		t.Fatal("shouldSkipCompression() should keep default gif skip rule when setting is empty")
	}
	if !svc.shouldSkipCompression("webp", "image/webp", "") {
		t.Fatal("shouldSkipCompression() should keep default webp skip rule when setting is empty")
	}
	if !svc.shouldSkipCompression("png", "image/png", " GIF , .PNG , image/svg+xml ") {
		t.Fatal("shouldSkipCompression() should match extension with case and spaces")
	}
	if !svc.shouldSkipCompression("svg", "image/svg+xml", "gif,svg") {
		t.Fatal("shouldSkipCompression() should match svg extension")
	}
	if svc.shouldSkipCompression("jpeg", "image/jpeg", "gif,svg") {
		t.Fatal("shouldSkipCompression() should not match unspecified jpeg")
	}
}

func TestProcessImageSaveOriginalNameUsesFinalExtension(t *testing.T) {
	svc := &ImageService{}
	fileBytes, _ := testLargePNGBytes(t)
	header := testHeader("sample.png", "image/png", len(fileBytes))

	processed, err := svc.ProcessImage(readSeekCloser{bytes.NewReader(fileBytes)}, header, models.Settings{
		AllowedTypes:     allImageTypes,
		SaveOriginalName: true,
		SaveWebp:         true,
		MainImageQuality: 10,
	}, 1)
	if err != nil {
		t.Fatalf("ProcessImage() error = %v", err)
	}
	if !regexp.MustCompile(`^sample-[a-f0-9]{32}\.webp$`).MatchString(processed.UniqueFileName) {
		t.Fatalf("ProcessImage() filename = %q, want sample.webp", processed.UniqueFileName)
	}
	if processed.MimeType != "image/webp" || processed.OutputExt != ".webp" {
		t.Fatalf("ProcessImage() mime/ext = %q/%q, want image/webp/.webp", processed.MimeType, processed.OutputExt)
	}
	if processed.ContentHash == "" || processed.ContentHash != HashBytes(processed.CompressedBytes) {
		t.Fatal("ProcessImage() should set content hash from final main image bytes")
	}
}

func TestProcessImageKeepsOriginalMetadataWhenWebPSavingsAreTooSmall(t *testing.T) {
	svc := &ImageService{}
	fileBytes, _ := testPNGBytes(t)
	header := testHeader("sample.png", "image/png", len(fileBytes))

	processed, err := svc.ProcessImage(readSeekCloser{bytes.NewReader(fileBytes)}, header, models.Settings{
		AllowedTypes:     allImageTypes,
		SaveOriginalName: true,
		SaveWebp:         true,
		MainImageQuality: 85,
	}, 1)
	if err != nil {
		t.Fatalf("ProcessImage() error = %v", err)
	}
	if !bytes.Equal(processed.CompressedBytes, fileBytes) {
		t.Fatal("ProcessImage() should keep the original bytes when savings are below the absolute threshold")
	}
	if !regexp.MustCompile(`^sample-[a-f0-9]{32}\.png$`).MatchString(processed.UniqueFileName) || processed.MimeType != "image/png" || processed.OutputExt != ".png" {
		t.Fatalf("ProcessImage() = %q %q %q, want sample.png image/png .png", processed.UniqueFileName, processed.MimeType, processed.OutputExt)
	}
	if processed.ContentHash != HashBytes(fileBytes) {
		t.Fatal("ProcessImage() content hash should use the retained original bytes")
	}
}

func TestProcessImagePNGGeneratesWebPThumbnail(t *testing.T) {
	svc := &ImageService{}
	fileBytes, _ := testPNGBytes(t)
	header := testHeader("sample.png", "image/png", len(fileBytes))

	processed, err := svc.ProcessImage(readSeekCloser{bytes.NewReader(fileBytes)}, header, models.Settings{
		AllowedTypes:     allImageTypes,
		SaveWebp:         true,
		Thumbnail:        true,
		MainImageQuality: 85,
	}, 1)
	if err != nil {
		t.Fatalf("ProcessImage() error = %v", err)
	}
	if len(processed.ThumbnailBytes) == 0 {
		t.Fatal("ProcessImage() should generate thumbnail bytes")
	}
	if _, err := webp.Decode(bytes.NewReader(processed.ThumbnailBytes)); err != nil {
		t.Fatalf("thumbnail should be webp: %v", err)
	}
}

func TestProcessImageGIFGeneratesWebPThumbnail(t *testing.T) {
	svc := &ImageService{}
	fileBytes := testGIFBytes(t)
	header := testHeader("sample.gif", "image/gif", len(fileBytes))

	processed, err := svc.ProcessImage(readSeekCloser{bytes.NewReader(fileBytes)}, header, models.Settings{AllowedTypes: allImageTypes, Thumbnail: true}, 1)
	if err != nil {
		t.Fatalf("ProcessImage() error = %v", err)
	}
	if len(processed.ThumbnailBytes) == 0 {
		t.Fatal("ProcessImage() should generate thumbnail bytes for decodable gif")
	}
	if _, err := webp.Decode(bytes.NewReader(processed.ThumbnailBytes)); err != nil {
		t.Fatalf("gif thumbnail should be webp: %v", err)
	}
}

func TestProcessImageSkipsThumbnailWhenDisabled(t *testing.T) {
	svc := &ImageService{}
	fileBytes, _ := testLargePNGBytes(t)
	header := testHeader("sample.png", "image/png", len(fileBytes))

	processed, err := svc.ProcessImage(readSeekCloser{bytes.NewReader(fileBytes)}, header, models.Settings{
		AllowedTypes:     allImageTypes,
		SaveWebp:         true,
		Thumbnail:        false,
		MainImageQuality: 10,
	}, 1)
	if err != nil {
		t.Fatalf("ProcessImage() error = %v", err)
	}
	if len(processed.ThumbnailBytes) != 0 {
		t.Fatalf("ThumbnailBytes = %d bytes, want 0 when setting.Thumbnail is false", len(processed.ThumbnailBytes))
	}
	if processed.OriginalSize != int64(len(fileBytes)) {
		t.Fatalf("OriginalSize = %d, want %d", processed.OriginalSize, len(fileBytes))
	}
}

func TestProcessImageRejectsEverythingWithoutAllowedTypes(t *testing.T) {
	data, _ := testPNGBytes(t)
	for _, allowed := range []string{"", " "} {
		if _, err := (&ImageService{}).ProcessImage(bytes.NewReader(data), testHeader("a.png", "image/png", len(data)), models.Settings{AllowedTypes: allowed}, 1); !errors.Is(err, ErrUnsupportedFormat) {
			t.Fatalf("allowed types %q: err = %v, want ErrUnsupportedFormat", allowed, err)
		}
	}
}

func TestProcessImageRejectsSVGAndInvalidWebP(t *testing.T) {
	svc := &ImageService{}
	for _, data := range [][]byte{[]byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), testWebPVP8XBytes(640, 360), []byte("not a decodable webp")} {
		for _, name := range []string{"fake.png", "fake.webp", "fake.svg"} {
			if _, err := svc.ProcessImage(bytes.NewReader(data), testHeader(name, "image/png", len(data)), models.Settings{AllowedTypes: allImageTypes, OriginalImage: true, SkipCompressFormat: "image/webp"}, 1); !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("accepted invalid input %s: %v", name, err)
			}
		}
	}
}

func TestProcessImagePreservesValidAnimatedWebP(t *testing.T) {
	data, err := os.ReadFile("testdata/animated.webp")
	if err != nil {
		t.Fatal(err)
	}
	svc := &ImageService{}
	processed, err := svc.ProcessImage(bytes.NewReader(data), testHeader("animated.webp", "image/webp", len(data)), models.Settings{AllowedTypes: allImageTypes}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, processed.CompressedBytes) || processed.Width != 16 || processed.Height != 16 || len(processed.ThumbnailBytes) != 0 {
		t.Fatal("animation changed")
	}
	for _, bad := range [][]byte{data[:len(data)-1], data[:32]} {
		if _, err := svc.ProcessImage(bytes.NewReader(bad), testHeader("a.webp", "image/webp", len(bad)), models.Settings{AllowedTypes: allImageTypes}, 1); err == nil {
			t.Fatal("truncated animation accepted")
		}
	}
}

func webpSourceCases() map[string]image.Image {
	r := rand.New(rand.NewPCG(1, 2))
	noise := func(pix []byte) {
		for i := range pix {
			pix[i] = byte(r.Uint32())
		}
	}
	cases := map[string]image.Image{}
	for _, ratio := range []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420,
		image.YCbCrSubsampleRatio440, image.YCbCrSubsampleRatio411, image.YCbCrSubsampleRatio410,
	} {
		img := image.NewYCbCr(image.Rect(0, 0, 67, 45), ratio)
		noise(img.Y)
		noise(img.Cb)
		noise(img.Cr)
		cases[ratio.String()] = img
		cases[ratio.String()+" sub-image"] = img.SubImage(image.Rect(3, 5, 40, 32))
	}
	img := image.NewNRGBA(image.Rect(-4, -2, 256, 254))
	noise(img.Pix)
	cases["NRGBA"] = img
	cases["NRGBA sub-image"] = img.SubImage(image.Rect(-1, 5, 40, 32))
	return cases
}

func TestWebPSourceKeepsEncodedBytes(t *testing.T) {
	for name, img := range webpSourceCases() {
		t.Run(name, func(t *testing.T) {
			source := webpSource(img)
			if source == img {
				t.Fatal("image was not converted")
			}
			for _, options := range []*webp.Options{{Quality: 0}, {Quality: 80}, {Quality: 100}, {Lossless: true}} {
				var want, got bytes.Buffer
				if err := webp.Encode(&want, img, options); err != nil {
					t.Fatal(err)
				}
				if err := webp.Encode(&got, source, options); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got.Bytes(), want.Bytes()) {
					t.Fatalf("encoded bytes differ with %+v", *options)
				}
			}
		})
	}
}

func BenchmarkWebPSource(b *testing.B) {
	bounds := image.Rect(0, 0, 4000, 3000)
	for name, img := range map[string]image.Image{
		"YCbCr420": image.NewYCbCr(bounds, image.YCbCrSubsampleRatio420),
		"NRGBA":    image.NewNRGBA(bounds),
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				webpSource(img)
			}
		})
	}
}
