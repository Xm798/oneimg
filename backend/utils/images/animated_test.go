package images

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"os"
	"testing"

	"oneimg/backend/models"

	"github.com/chai2010/webp"
)

func buildStaticGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	palette := color.Palette{color.RGBA{R: 20, G: 120, B: 220, A: 255}, color.White}
	img := image.NewPaletted(image.Rect(0, 0, w, h), palette)
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildMultiFrameGIFWithOffset(t *testing.T, w, h int) []byte {
	t.Helper()
	palette := color.Palette{color.RGBA{R: 0, G: 0, B: 0, A: 0}, color.RGBA{R: 255, G: 0, B: 0, A: 255}, color.RGBA{R: 0, G: 255, B: 0, A: 255}}
	f0 := image.NewPaletted(image.Rect(2, 2, w-2, h-2), palette)
	for y := 2; y < h-2; y++ {
		for x := 2; x < w-2; x++ {
			f0.SetColorIndex(x, y, 1)
		}
	}
	f1 := image.NewPaletted(image.Rect(0, 0, w, h), palette)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			f1.SetColorIndex(x, y, 2)
		}
	}
	var buf bytes.Buffer
	err := gif.EncodeAll(&buf, &gif.GIF{
		Image: []*image.Paletted{f0, f1},
		Delay: []int{10, 10},
		Config: image.Config{
			ColorModel: palette,
			Width:      w,
			Height:     h,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildOffsetAnimatedWebP(t *testing.T, canvasW, canvasH, offsetX, offsetY, fw, fh int) []byte {
	t.Helper()
	sub := image.NewNRGBA(image.Rect(0, 0, fw, fh))
	for y := 0; y < fh; y++ {
		for x := 0; x < fw; x++ {
			sub.SetNRGBA(x, y, color.NRGBA{R: 240, G: 60, B: 80, A: 200})
		}
	}
	var encoded bytes.Buffer
	if err := webp.Encode(&encoded, sub, &webp.Options{Lossless: true}); err != nil {
		t.Fatal(err)
	}
	subChunks, err := riffChunks(encoded.Bytes()[12:])
	if err != nil {
		t.Fatal(err)
	}

	var framePayload []byte
	var hdr [16]byte
	putUint24(hdr[0:3], offsetX/2)
	putUint24(hdr[3:6], offsetY/2)
	putUint24(hdr[6:9], fw-1)
	putUint24(hdr[9:12], fh-1)
	putUint24(hdr[12:15], 100)
	hdr[15] = 0
	framePayload = append(framePayload, hdr[:]...)
	for _, c := range subChunks {
		if c.kind == "ALPH" || c.kind == "VP8 " || c.kind == "VP8L" {
			framePayload = appendRIFFChunk(framePayload, c.kind, c.data)
		}
	}

	out := make([]byte, 12)
	copy(out[:4], "RIFF")
	copy(out[8:12], "WEBP")
	var vp8x [10]byte
	vp8x[0] = 0x12 // Alpha + Animation
	putUint24(vp8x[4:7], canvasW-1)
	putUint24(vp8x[7:10], canvasH-1)
	out = appendRIFFChunk(out, "VP8X", vp8x[:])
	anim := []byte{0x10, 0x20, 0x30, 0xff, 0x00, 0x00}
	out = appendRIFFChunk(out, "ANIM", anim)
	out = appendRIFFChunk(out, "ANMF", framePayload)
	out = appendRIFFChunk(out, "ANMF", framePayload)
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out
}

func TestProcessImageAnimatedWebPGeneratesPosterAndThumbnail(t *testing.T) {
	data, err := os.ReadFile("testdata/animated.webp")
	if err != nil {
		t.Fatal(err)
	}
	svc := &ImageService{}
	processed, err := svc.ProcessImage(
		bytes.NewReader(data),
		testHeader("animated.webp", "image/webp", len(data)),
		models.Settings{AllowedTypes: allImageTypes, Thumbnail: true, AnimatedPoster: true, MainImageQuality: 85},
		1,
	)
	if err != nil {
		t.Fatalf("ProcessImage animated webp failed: %v", err)
	}
	if !processed.IsAnimated {
		t.Fatal("expected IsAnimated=true")
	}
	if !bytes.Equal(data, processed.CompressedBytes) {
		t.Fatal("animated webp main bytes should be preserved")
	}
	if len(processed.PosterBytes) == 0 {
		t.Fatal("expected non-empty PosterBytes")
	}
	if len(processed.ThumbnailBytes) == 0 {
		t.Fatal("expected non-empty ThumbnailBytes")
	}

	w, h, animated, err := inspectWebP(processed.PosterBytes)
	if err != nil || animated || w != 16 || h != 16 {
		t.Fatalf("poster inspect = %dx%d animated=%v err=%v", w, h, animated, err)
	}
	if _, err := webp.Decode(bytes.NewReader(processed.ThumbnailBytes)); err != nil {
		t.Fatalf("thumbnail webp decode failed: %v", err)
	}

	thumbOnly, err := svc.ProcessImage(
		bytes.NewReader(data),
		testHeader("animated.webp", "image/webp", len(data)),
		models.Settings{AllowedTypes: allImageTypes, Thumbnail: true, AnimatedPoster: false},
		1,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(thumbOnly.PosterBytes) != 0 || len(thumbOnly.ThumbnailBytes) == 0 {
		t.Fatalf("thumbOnly poster=%d thumb=%d", len(thumbOnly.PosterBytes), len(thumbOnly.ThumbnailBytes))
	}
}

func TestProcessImageOffsetAnimatedWebPCompositesCanvas(t *testing.T) {
	data := buildOffsetAnimatedWebP(t, 20, 14, 4, 2, 8, 6)
	svc := &ImageService{}
	processed, err := svc.ProcessImage(
		bytes.NewReader(data),
		testHeader("offset.webp", "image/webp", len(data)),
		models.Settings{AllowedTypes: allImageTypes, AnimatedPoster: true, MainImageQuality: 90},
		1,
	)
	if err != nil {
		t.Fatalf("ProcessImage offset animated webp failed: %v", err)
	}
	if !processed.IsAnimated || len(processed.PosterBytes) == 0 {
		t.Fatalf("expected animated poster, got isAnimated=%v len=%d", processed.IsAnimated, len(processed.PosterBytes))
	}
	img, err := webp.Decode(bytes.NewReader(processed.PosterBytes))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds().Dx() != 20 || img.Bounds().Dy() != 14 {
		t.Fatalf("poster dims = %dx%d, want 20x14", img.Bounds().Dx(), img.Bounds().Dy())
	}
}

func TestProcessImageAnimatedVsStaticGIF(t *testing.T) {
	svc := &ImageService{}

	staticGIF := buildStaticGIF(t, 24, 16)
	staticRes, err := svc.ProcessImage(
		bytes.NewReader(staticGIF),
		testHeader("static.gif", "image/gif", len(staticGIF)),
		models.Settings{AllowedTypes: allImageTypes, Thumbnail: true, AnimatedPoster: true, SkipCompressFormat: "image/gif"},
		1,
	)
	if err != nil {
		t.Fatalf("static gif failed: %v", err)
	}
	if staticRes.IsAnimated {
		t.Fatal("static gif should not be marked animated")
	}
	if len(staticRes.PosterBytes) != 0 {
		t.Fatalf("static gif should not generate poster, got %d bytes", len(staticRes.PosterBytes))
	}

	animGIF := buildMultiFrameGIFWithOffset(t, 24, 16)
	animRes, err := svc.ProcessImage(
		bytes.NewReader(animGIF),
		testHeader("anim.gif", "image/gif", len(animGIF)),
		models.Settings{AllowedTypes: allImageTypes, SaveWebp: true, SkipCompressFormat: "image/png", Thumbnail: true, AnimatedPoster: true},
		1,
	)
	if err != nil {
		t.Fatalf("animated gif failed: %v", err)
	}
	if !animRes.IsAnimated {
		t.Fatal("multi-frame gif should be marked animated")
	}
	if animRes.MimeType != "image/gif" {
		t.Fatalf("animated gif must stay image/gif even when SaveWebp=true, got %s", animRes.MimeType)
	}
	if len(animRes.PosterBytes) == 0 || len(animRes.ThumbnailBytes) == 0 {
		t.Fatalf("expected poster & thumb for animated gif, got poster=%d thumb=%d", len(animRes.PosterBytes), len(animRes.ThumbnailBytes))
	}
	posterImg, err := webp.Decode(bytes.NewReader(animRes.PosterBytes))
	if err != nil {
		t.Fatal(err)
	}
	if posterImg.Bounds().Dx() != 24 || posterImg.Bounds().Dy() != 16 {
		t.Fatalf("gif poster dims = %dx%d, want 24x16", posterImg.Bounds().Dx(), posterImg.Bounds().Dy())
	}
}

func TestAnimatedWebPFirstFrameIgnoresBackgroundColor(t *testing.T) {
	data := buildOffsetAnimatedWebP(t, 20, 14, 4, 2, 8, 6)
	anim := bytes.Index(data, []byte("ANIM"))
	copy(data[anim+8:], []byte{0xff, 0xff, 0xff, 0xff})
	frame, err := decodeAnimatedWebPFirstFrame(data, 20, 14)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, a := frame.At(0, 0).RGBA(); a != 0 {
		t.Fatalf("canvas alpha = %d, want transparent", a>>8)
	}
	if got := frame.(*image.RGBA).RGBAAt(5, 3); got != (color.RGBA{R: 188, G: 47, B: 62, A: 200}) {
		t.Fatalf("frame pixel = %v", got)
	}

	got, err := (&ImageService{}).ProcessImage(bytes.NewReader(data), testHeader("a.webp", "image/webp", len(data)), models.Settings{AllowedTypes: allImageTypes, AnimatedPoster: true, Thumbnail: true}, 1)
	if err != nil {
		t.Fatal(err)
	}
	for name, encoded := range map[string][]byte{"poster": got.PosterBytes, "thumbnail": got.ThumbnailBytes} {
		img, err := webp.Decode(bytes.NewReader(encoded))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
			t.Fatalf("%s corner alpha = %d, want transparent", name, a>>8)
		}
	}
}
