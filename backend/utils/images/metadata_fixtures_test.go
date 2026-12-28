package images

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"os"
	"slices"
	"testing"

	"github.com/chai2010/webp"
	"github.com/disintegration/imaging"

	"oneimg/backend/models"
)

// Written by exiftool, ImageMagick and ffmpeg, so they do not depend on this package's own encoders.
// "SECRET-" marks every text field; the location is stored as EXIF GPS, XMP and MP4 metadata.
var metadataFixtures = []struct {
	file, format string
	orientation  uint16
	icc          []byte
}{
	{"gps-orientation-icc.jpg", "jpeg", 6, []byte("OneImg test RGB")},
	{"mpf-motion-photo.jpg", "jpeg", 6, nil},
	{"exif-xmp.png", "png", 6, []byte("iCCP")},
	{"exif-xmp.webp", "webp", 8, []byte("OneImg test RGB")},
	{"xmp-animated.gif", "gif", 1, nil},
}

func readFixture(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertNoMetadata(t *testing.T, name string, data []byte) {
	t.Helper()
	for _, marker := range []string{
		"SECRET-", "http://ns.adobe.com/", "xmpmeta", "XMP DataXMP", "Photoshop 3.0", "MPF\x00", "ftyp", "moov", "\xa9xyz",
		"35.6762", "\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x88\x25", // Big-endian Orientation followed by a GPS IFD pointer.
	} {
		if bytes.Contains(data, []byte(marker)) {
			t.Fatalf("%s still contains %q", name, marker)
		}
	}
}

// assertExifOnlyOrientation parses every EXIF block and requires a single IFD0 Orientation entry.
func assertExifOnlyOrientation(t *testing.T, data []byte, format string, want uint16) {
	t.Helper()
	var blocks [][]byte
	switch format {
	case "jpeg":
		for pos := 2; ; {
			marker, payload, next, ok := nextJPEGSegment(data, pos)
			if !ok {
				t.Fatal("stripped JPEG cannot be parsed")
			}
			if marker == jpegEOI {
				if next != len(data) {
					t.Fatalf("%d bytes follow the end of the JPEG", len(data)-next)
				}
				break
			}
			if marker == 0xe1 {
				blocks = append(blocks, bytes.TrimPrefix(payload, exifPrefix))
			}
			if marker == jpegSOS {
				next = jpegScanEnd(data, next)
			}
			pos = next
		}
	case "png":
		for pos := len(pngSignature); pos < len(data); {
			kind, payload, next, ok := nextPNGChunk(data, pos)
			if !ok {
				t.Fatal("stripped PNG cannot be parsed")
			}
			if kind == "eXIf" {
				blocks = append(blocks, payload)
			}
			pos = next
		}
	case "webp":
		chunks, err := riffChunks(data[12:])
		if err != nil {
			t.Fatal(err)
		}
		for _, chunk := range chunks {
			if chunk.kind == "EXIF" {
				blocks = append(blocks, chunk.data)
			}
		}
		if flagged := chunks[0].kind == "VP8X" && chunks[0].data[0]&webpEXIFFlag != 0; flagged != (len(blocks) > 0) {
			t.Fatal("VP8X EXIF flag does not match the chunks")
		}
	}
	if want == 1 {
		if len(blocks) != 0 {
			t.Fatalf("unexpected EXIF blocks: %x", blocks)
		}
		return
	}
	if len(blocks) != 1 || len(blocks[0]) != 26 || binary.LittleEndian.Uint16(blocks[0][8:]) != 1 || extractTIFFOrientation(blocks[0]) != want {
		t.Fatalf("EXIF = %x, want only orientation %d", blocks, want)
	}
}

func decodeAllFrames(t *testing.T, data []byte, format string) []image.Image {
	t.Helper()
	if format == "gif" {
		all, err := gif.DecodeAll(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		frames := make([]image.Image, len(all.Image))
		for i := range all.Image {
			frames[i] = all.Image[i]
		}
		return frames
	}
	img, err := imaging.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return []image.Image{img}
}

func TestProcessImageStripsRealMetadataLosslessly(t *testing.T) {
	svc := &ImageService{}
	for _, tt := range metadataFixtures {
		t.Run(tt.file, func(t *testing.T) {
			data := readFixture(t, tt.file)
			want := decodeAllFrames(t, data, tt.format)
			visualW, visualH := 48, 32
			if tt.orientation >= 5 {
				visualW, visualH = visualH, visualW
			}
			for name, setting := range map[string]models.Settings{
				"original image": {OriginalImage: true, SaveWebp: true},
				"skipped format": {SaveWebp: true, SkipCompressFormat: tt.format},
				"webp disabled":  {},
				"webp too large": {SaveWebp: true, MainImageQuality: 100, SkipCompressFormat: "none"},
			} {
				t.Run(name, func(t *testing.T) {
					setting.AllowedTypes = allImageTypes
					setting.StripMetadata, setting.Thumbnail, setting.AnimatedPoster = true, true, true
					got, err := svc.ProcessImage(bytes.NewReader(data), testHeader(tt.file, "image/"+tt.format, len(data)), setting, 1)
					if err != nil {
						t.Fatal(err)
					}
					if got.Format != tt.format || got.Width != visualW || got.Height != visualH {
						t.Fatalf("stored %s %dx%d, want %s %dx%d", got.Format, got.Width, got.Height, tt.format, visualW, visualH)
					}
					if got.ContentHash != HashBytes(got.CompressedBytes) || got.OriginalSize != int64(len(data)) {
						t.Fatal("hash or original size is wrong")
					}
					assertNoMetadata(t, "main image", got.CompressedBytes)
					assertNoMetadata(t, "thumbnail", got.ThumbnailBytes)
					assertNoMetadata(t, "poster", got.PosterBytes)
					assertExifOnlyOrientation(t, got.CompressedBytes, tt.format, tt.orientation)
					assertExifOnlyOrientation(t, got.ThumbnailBytes, "webp", 1)
					if tt.icc != nil && !bytes.Contains(got.CompressedBytes, tt.icc) {
						t.Fatal("ICC profile lost")
					}
					frames := decodeAllFrames(t, got.CompressedBytes, tt.format)
					if len(frames) != len(want) {
						t.Fatalf("%d frames, want %d", len(frames), len(want))
					}
					for i := range want {
						assertImagesEqual(t, frames[i], want[i])
					}

					setting.StripMetadata = false
					raw, err := svc.ProcessImage(bytes.NewReader(data), testHeader(tt.file, "image/"+tt.format, len(data)), setting, 1)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(raw.CompressedBytes, data) {
						t.Fatal("stored bytes differ from the upload with metadata stripping off")
					}
				})
			}
		})
	}
}

func TestReencodingAppliesPNGAndWebPOrientation(t *testing.T) {
	svc := &ImageService{}
	for _, tt := range metadataFixtures {
		if tt.orientation == 1 {
			continue
		}
		data := readFixture(t, tt.file)
		raw := decodeAllFrames(t, data, tt.format)[0]
		got, _, err := svc.decodeBytes(data)
		if err != nil {
			t.Fatal(err)
		}
		rotate := imaging.Rotate270
		if tt.orientation == 8 {
			rotate = imaging.Rotate90
		}
		assertImagesEqual(t, got, rotate(raw))
	}
}

func TestAnimatedWebPOrientationIsKeptAndAppliedToPoster(t *testing.T) {
	data := injectWebPMetadata(t, buildOffsetAnimatedWebP(t, 20, 14, 4, 2, 8, 6), buildRichEXIFPayload(binary.BigEndian, 6, "SECRET-MAKE", "SECRET-MODEL", true), nil, nil)
	got, err := (&ImageService{}).ProcessImage(bytes.NewReader(data), testHeader("a.webp", "image/webp", len(data)), models.Settings{AllowedTypes: allImageTypes, StripMetadata: true, AnimatedPoster: true, Thumbnail: true}, 1)
	if err != nil {
		t.Fatal(err)
	}
	assertNoMetadata(t, "main image", got.CompressedBytes)
	assertExifOnlyOrientation(t, got.CompressedBytes, "webp", 6)
	w, h, _, err := inspectWebP(got.PosterBytes)
	if err != nil || w != 14 || h != 20 || got.Width != 14 || got.Height != 20 {
		t.Fatalf("poster %dx%d, record %dx%d, want 14x20: %v", w, h, got.Width, got.Height, err)
	}
}

func TestTolerantContainersAreAcceptedAndNormalized(t *testing.T) {
	static, animated := testGIFBytes(t), testAnimatedGIFBytes(t)
	base := testJPEGBytes(t, 24, 16)
	exif := buildJPEGSegment(0xe1, buildRichEXIFPayload(binary.LittleEndian, 1, "SECRET-MAKE", "SECRET-MODEL", true))
	stray := injectJPEGSegments(base, []byte{0x00}, exif, []byte{0x00, 0x12, 0xff, 0x00, 0xff, 0xd3})
	for _, tt := range []struct {
		name, format string
		data, want   []byte
	}{
		{"static GIF without trailer", "gif", static[:len(static)-1], static},
		{"animated GIF without trailer", "gif", animated[:len(animated)-1], animated},
		{"GIF with data after trailer", "gif", append(slices.Clone(animated), "SECRET-TRAILER"...), animated},
		{"JPEG with stray bytes between segments", "jpeg", stray, base},
		{"JPEG with data after EOI", "jpeg", append(slices.Clone(base), "SECRET-TRAILER"...), base},
	} {
		for _, saveWebp := range []bool{false, true} {
			for _, strip := range []bool{false, true} {
				got, err := (&ImageService{}).ProcessImage(bytes.NewReader(tt.data), testHeader("a", "image/"+tt.format, len(tt.data)),
					models.Settings{AllowedTypes: allImageTypes, StripMetadata: strip, SaveWebp: saveWebp, SkipCompressFormat: "none", AnimatedPoster: true, Thumbnail: true, MainImageQuality: 85}, 1)
				if err != nil {
					t.Fatalf("%s (webp=%v strip=%v): %v", tt.name, saveWebp, strip, err)
				}
				want := tt.data
				if strip {
					want = tt.want
				}
				if !bytes.Equal(got.CompressedBytes, want) {
					t.Fatalf("%s (webp=%v strip=%v): unexpected stored bytes", tt.name, saveWebp, strip)
				}
			}
		}
	}
	for _, cut := range []int{2, 20} {
		for _, data := range [][]byte{static, animated} {
			if _, err := StripMetadata(data[:len(data)-cut], "gif"); !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("GIF truncated by %d bytes: %v", cut, err)
			}
		}
	}
}

func TestStripJPEGDropsEmbeddedPreviews(t *testing.T) {
	base := testJPEGBytes(t, 24, 16)
	data := injectJPEGSegments(base,
		buildJPEGSegment(0xe0, append([]byte("JFIF\x00\x01\x02\x01\x00\x48\x00\x48\x04\x01"), "SECRET-PIXELS"...)),
		buildJPEGSegment(0xe0, []byte("JFXX\x00\x10\xff\xd8SECRET-PREVIEW\xff\xd9")),
		buildJPEGSegment(0xee, []byte("Adobe\x00\x64\x00\x00\x00\x00\x01SECRET-ADOBE")))
	got, err := StripMetadata(data, "jpeg")
	if err != nil {
		t.Fatal(err)
	}
	want := injectJPEGSegments(base, buildJPEGSegment(0xe0, []byte("JFIF\x00\x01\x02\x01\x00\x48\x00\x48\x00\x00")), buildJPEGSegment(0xee, []byte("Adobe\x00\x64\x00\x00\x00\x00\x01")))
	if !bytes.Equal(got, want) {
		t.Fatalf("header = %q", got[:80])
	}
}

func TestStripDropsUnknownMetadataContainers(t *testing.T) {
	pngBase, _ := testPNGBytes(t)
	got, err := StripMetadata(injectPNGChunks(pngBase, buildPNGChunk("caBX", []byte("SECRET-C2PA"))), "png")
	if err != nil || !bytes.Equal(got, pngBase) {
		t.Fatalf("PNG kept an unknown chunk: %v", err)
	}
	gifBase := testAnimatedGIFBytes(t)
	iptc := append([]byte("\x21\xff\x0bMGKIPTC0000\x0bSECRET-IPTC\x00"), gifTrailer)
	got, err = StripMetadata(append(slices.Clone(gifBase[:len(gifBase)-1]), iptc...), "gif")
	if err != nil || !bytes.Equal(got, gifBase) {
		t.Fatalf("GIF kept an unknown application extension: %v", err)
	}
}

func TestUnstrippableImageIsReencodedOrRejected(t *testing.T) {
	svc := &ImageService{}
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	broken := []byte("\xff\xd8\xff\xe1\xff\xffSECRET-MAKE")
	setting := models.Settings{AllowedTypes: allImageTypes, StripMetadata: true, SaveWebp: true, SkipCompressFormat: "gif"}
	got, format, _, err := svc.processMainImage(broken, image.Config{}, img, "jpeg", "image/jpeg", setting)
	if err != nil || format != "webp" {
		t.Fatalf("fallback = %q, %v, want webp", format, err)
	}
	if _, err := webp.Decode(bytes.NewReader(got)); err != nil {
		t.Fatal(err)
	}
	for name, setting := range map[string]models.Settings{
		"original image": {StripMetadata: true, OriginalImage: true, SaveWebp: true},
		"skipped format": {StripMetadata: true, SaveWebp: true, SkipCompressFormat: "jpeg"},
		"webp disabled":  {StripMetadata: true},
	} {
		if got, _, _, err := svc.processMainImage(broken, image.Config{}, img, "jpeg", "image/jpeg", setting); !errors.Is(err, ErrMetadataUnreadable) || got != nil {
			t.Fatalf("%s: stored %d bytes, %v", name, len(got), err)
		}
	}

	// An animation cannot be re-encoded, so damage after the second frame is an error.
	animated := testAnimatedGIFBytes(t)
	damaged := append(slices.Clone(animated[:len(animated)-1]), "\x21\xfe\x20SECRET-COMMENT"...)
	if _, err := svc.ProcessImage(bytes.NewReader(damaged), testHeader("a.gif", "image/gif", len(damaged)), setting, 1); !errors.Is(err, ErrMetadataUnreadable) {
		t.Fatalf("damaged animation: %v", err)
	}
}

func TestInspectOriginalImageReportsVisualSize(t *testing.T) {
	info, err := (&ImageService{}).InspectOriginalImageContext(context.Background(), readFixture(t, "exif-xmp.webp"), "a.webp", "image/webp")
	if err != nil || info.Width != 32 || info.Height != 48 {
		t.Fatalf("info = %+v, %v", info, err)
	}
}

func decodeWebPImageChunks(data []byte, cfg image.Config) (image.Image, error) {
	chunks, err := riffChunks(data[12:])
	if err != nil {
		return nil, err
	}
	var alpha *riffChunk
	for i, chunk := range chunks {
		switch chunk.kind {
		case "ALPH":
			alpha = &chunks[i]
		case "VP8 ", "VP8L":
			img, err := webp.Decode(bytes.NewReader(buildStaticFrameWebP(cfg.Width, cfg.Height, alpha, chunk)))
			if err != nil {
				return nil, err
			}
			return applyOrientation(img, imageOrientation(data, "webp")), nil
		}
	}
	return nil, ErrUnsupportedFormat
}

func FuzzStripMetadata(f *testing.F) {
	for _, tt := range metadataFixtures {
		f.Add(readFixture(f, tt.file))
	}
	f.Add(readFixture(f, "animated.webp"))
	f.Add([]byte("\xff\xd8\xff\xe1\x00\x08Exif\x00\x00\xff\xd9"))
	f.Add([]byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00"))
	svc := &ImageService{}
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, format := range []string{"jpeg", "png", "webp", "gif"} {
			stripped, err := StripMetadata(data, format)
			if err != nil {
				continue
			}
			if len(stripped) > len(data)+64 {
				t.Fatalf("%s grew from %d to %d bytes", format, len(data), len(stripped))
			}
			again, err := StripMetadata(stripped, format)
			if err != nil || !bytes.Equal(again, stripped) {
				t.Fatalf("%s: stripping twice changes the result: %v", format, err)
			}
		}

		cfg, format, animated, err := inspectConfig(data)
		if err != nil || cfg.Width*cfg.Height > 1<<16 {
			return
		}
		if animated {
			_, _ = preservedBytes(data, format, cfg, animated, models.Settings{StripMetadata: true})
			return
		}
		want, _, err := svc.decodeBytes(data)
		if err != nil {
			return
		}
		if format == "webp" {
			// libwebp continues a damaged bitstream into the chunks that follow it, so
			// the reference is the image data on its own.
			if want, err = decodeWebPImageChunks(data, cfg); err != nil {
				return
			}
		}
		stripped, err := preservedBytes(data, format, cfg, animated, models.Settings{StripMetadata: true})
		if err != nil {
			t.Fatalf("decodable %s cannot be stripped: %v", format, err)
		}
		got, _, err := svc.decodeBytes(stripped)
		if err != nil {
			t.Fatalf("stripped %s cannot be decoded: %v", format, err)
		}
		assertImagesEqual(t, got, want)
	})
}

func TestStripJPEGKeepsProgressiveScans(t *testing.T) {
	data := readFixture(t, "mpf-motion-photo.jpg")
	scans := bytes.Count(data, []byte{0xff, jpegSOS})
	got, err := StripMetadata(data, "jpeg")
	if err != nil {
		t.Fatal(err)
	}
	// The gain map holds the one remaining scan.
	if kept := bytes.Count(got, []byte{0xff, jpegSOS}); kept < 2 || kept != scans-1 {
		t.Fatalf("%d of %d scans kept", kept, scans)
	}
	if _, err := jpeg.Decode(bytes.NewReader(got)); err != nil {
		t.Fatal(err)
	}
}
