package images

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"oneimg/backend/models"
	"path/filepath"
	"strings"
	"time"

	"github.com/chai2010/webp"
	"github.com/disintegration/imaging"
	"golang.org/x/exp/slices"
)

// 常量定义
const (
	DefaultCompressQuality = 85
	ThumbnailMaxWidth      = 300
	ThumbnailMaxHeight     = 300
	ThumbnailQuality       = 80
	MinWebPSavingsBytes    = 32 * 1024
	MinWebPSavingsRatio    = 0.05
)

// 特殊格式常量
var (
	ErrUnsupportedFormat  = errors.New("unsupported image format")
	ErrFileTooLarge       = errors.New("file size exceeds limit")
	ErrMissingContentType = errors.New("missing content type")
	ErrSVGThumbnail       = errors.New("svg thumbnail generation not supported")
)

type ImageService struct {
	decodeRaster func([]byte, string) (image.Image, error)
}

var ImageSvc *ImageService

// InitImageService 初始化图片服务（线程安全）
func InitImageService() {
	if ImageSvc == nil {
		ImageSvc = &ImageService{}
	}
}

// ProcessedImage 处理后的图片数据
type ProcessedImage struct {
	OriginalSize    int64  // 原始文件字节数
	CompressedBytes []byte // 处理后的字节
	ThumbnailBytes  []byte // 缩略图字节
	PosterBytes     []byte // Still first frame of an animation, as WebP
	IsAnimated      bool   // More than one frame
	Width           int    // 图片宽度
	Height          int    // 图片高度
	Format          string // 最终格式
	MimeType        string // 最终MIME类型
	OutputExt       string // 输出文件扩展名
	UniqueFileName  string // 唯一文件名
	ContentHash     string // 最终主图字节哈希
}

type OriginalImageInfo struct {
	Width          int
	Height         int
	Format         string
	MimeType       string
	IsAnimated     bool
	ThumbnailBytes []byte
}

// InspectOriginalImageContext 只读取原图元数据并生成内部缩略图，不改变主图字节。
func (s *ImageService) InspectOriginalImageContext(ctx context.Context, data []byte) (*OriginalImageInfo, error) {
	_, release, err := AcquireProcessing(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	cfg, format, animated, err := inspectConfig(data)
	if err != nil {
		return nil, err
	}
	info := &OriginalImageInfo{Width: cfg.Width, Height: cfg.Height, Format: format, MimeType: mimeTypeFor(format), IsAnimated: animated}
	if animated {
		frame, err := s.decodeFirstFrame(data, format, cfg.Width, cfg.Height)
		if err != nil {
			return nil, err
		}
		info.Width, info.Height = frame.Bounds().Dx(), frame.Bounds().Dy()
		info.ThumbnailBytes, err = s.generateThumbnail(frame)
		return info, err
	}
	img, err := s.decodeAs(data, format)
	if err != nil {
		return nil, err
	}
	info.Width, info.Height = img.Bounds().Dx(), img.Bounds().Dy()
	info.ThumbnailBytes, err = s.generateThumbnail(img)
	return info, err
}

func (s *ImageService) ProcessImage(file io.Reader, header *multipart.FileHeader, setting models.Settings, role int) (*ProcessedImage, error) {
	return s.ProcessImageContext(context.Background(), file, header, setting, role)
}

func (s *ImageService) ProcessImageContext(ctx context.Context, file io.Reader, header *multipart.FileHeader, setting models.Settings, role int) (*ProcessedImage, error) {
	ctx, release, err := AcquireProcessing(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	data, err := ReadBounded(ctx, file, int64(setting.MaxFileSize))
	if err != nil {
		return nil, err
	}
	cfg, format, animated, err := inspectConfig(data)
	if err != nil {
		return nil, err
	}
	mime := mimeTypeFor(format)
	// The confirmed format, not the declared MIME or filename, controls admission.
	if !slices.Contains(strings.Split(setting.AllowedTypes, ","), mime) {
		return nil, ErrUnsupportedFormat
	}
	processed := &ProcessedImage{OriginalSize: int64(len(data)), Width: cfg.Width, Height: cfg.Height, Format: format, MimeType: mime, IsAnimated: animated}
	if animated {
		if imageOrientation(data, format) >= 5 {
			processed.Width, processed.Height = cfg.Height, cfg.Width
		}
		processed.CompressedBytes, err = preservedBytes(data, format, cfg, true, setting)
		if err != nil {
			return nil, err
		}
		data = nil
		if setting.AnimatedPoster || setting.Thumbnail {
			frame, err := s.decodeFirstFrame(processed.CompressedBytes, format, cfg.Width, cfg.Height)
			if err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if setting.AnimatedPoster {
				processed.PosterBytes, err = s.generateAnimatedPoster(frame, normalizePosterQuality(setting.MainImageQuality))
				if err != nil {
					return nil, err
				}
			}
			if setting.Thumbnail {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				processed.ThumbnailBytes, err = s.generateThumbnail(frame)
				if err != nil {
					return nil, err
				}
			}
		}
	} else {
		img, err := s.decodeAs(data, format)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		processed.Width, processed.Height = img.Bounds().Dx(), img.Bounds().Dy()
		processed.CompressedBytes, processed.Format, processed.MimeType, err = s.processMainImage(data, cfg, img, format, mime, setting)
		if err != nil {
			return nil, err
		}
		data = nil
		if setting.Thumbnail {
			processed.ThumbnailBytes, err = s.generateThumbnail(img)
			if err != nil {
				return nil, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	processed.OutputExt = extensionForImage(processed.Format, processed.MimeType)
	processed.UniqueFileName = s.BuildOutputFileName(header.Filename, processed.OutputExt, setting, role)
	processed.ContentHash = HashBytes(processed.CompressedBytes)
	return processed, nil
}

func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// processMainImage 处理主图片（拆分逻辑，提高可读性）
func (s *ImageService) processMainImage(
	fileBytes []byte,
	cfg image.Config,
	img image.Image,
	format, mimeType string,
	setting models.Settings,
) ([]byte, string, string, error) {
	kept, keepErr := preservedBytes(fileBytes, format, cfg, false, setting)

	// OriginalImage takes precedence over SaveWebp.
	if setting.OriginalImage || !setting.SaveWebp || s.shouldSkipCompression(format, mimeType, setting.SkipCompressFormat) {
		return kept, format, mimeType, keepErr
	}

	webpData, err := s.convertToWebP(img, normalizeMainImageQuality(setting.MainImageQuality))
	if err != nil {
		return nil, "", "", fmt.Errorf("convert to webp: %w", err)
	}
	// Re-encoding drops all metadata, so it also covers images that cannot be stripped losslessly.
	if keepErr == nil && !shouldUseWebP(kept, webpData) {
		return kept, format, mimeType, nil
	}
	return webpData, "webp", "image/webp", nil
}

func shouldUseWebP(original, encoded []byte) bool {
	if len(original) == 0 || len(encoded) >= len(original) {
		return false
	}
	savedBytes := len(original) - len(encoded)
	savedRatio := float64(savedBytes) / float64(len(original))
	return savedBytes >= MinWebPSavingsBytes && savedRatio >= MinWebPSavingsRatio
}

// generateThumbnail 生成 WebP 缩略图。空图不生成缩略图，由前端回退主图预览。
func (s *ImageService) generateThumbnail(img image.Image) ([]byte, error) {
	if img.Bounds().Dx() == 0 && img.Bounds().Dy() == 0 {
		return []byte{}, ErrSVGThumbnail
	}
	return s.convertToWebP(imaging.Fit(img, ThumbnailMaxWidth, ThumbnailMaxHeight, imaging.Linear), ThumbnailQuality)
}

func (s *ImageService) shouldSkipCompression(format, mimeType, skipFormats string) bool {
	rules := parseFormatList(skipFormats)
	if len(rules) == 0 {
		rules = parseFormatList("image/gif,image/webp")
	}

	format = normalizeFormatToken(format)
	mimeType = normalizeFormatToken(mimeType)
	ext := strings.TrimPrefix(format, ".")

	for _, rule := range rules {
		if rule == "" {
			continue
		}
		if rule == mimeType || rule == format || rule == ext || rule == "."+ext {
			return true
		}
		if strings.HasPrefix(rule, "image/") && strings.TrimPrefix(rule, "image/") == ext {
			return true
		}
	}
	return false
}

func parseFormatList(value string) []string {
	parts := strings.Split(value, ",")
	formats := make([]string, 0, len(parts))
	for _, part := range parts {
		format := normalizeFormatToken(part)
		if format != "" {
			formats = append(formats, format)
		}
	}
	return formats
}

func normalizeFormatToken(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "jpg" {
		return "jpeg"
	}
	if value == ".jpg" {
		return ".jpeg"
	}
	return value
}

// mimeTypeFor requires a format that inspectConfig returned.
func mimeTypeFor(format string) string {
	return "image/" + format
}

func extensionForImage(format, mimeType string) string {
	outputExt := map[string]string{
		"image/jpeg":    ".jpg",
		"image/png":     ".png",
		"image/gif":     ".gif",
		"image/webp":    ".webp",
		"image/svg+xml": ".svg",
		"image/bmp":     ".bmp",
		"image/tiff":    ".tiff",
		"image/heic":    ".heic",
		"image/heif":    ".heif",
	}
	if ext := outputExt[mimeType]; ext != "" {
		return ext
	}
	format = strings.TrimPrefix(format, ".")
	if format == "" {
		return ""
	}
	return "." + format
}

// BuildOutputFileName applies the existing naming policy to a validated media extension.
func (s *ImageService) BuildOutputFileName(original, ext string, setting models.Settings, role int) string {
	id := mustObjectID()
	name := ""
	if setting.SaveOriginalName {
		name = strings.TrimSuffix(original, filepath.Ext(original))
	} else {
		pattern := setting.FileName
		if pattern == "" || pattern == "{random}" || pattern == "{uuid}" {
			return id + ext
		}
		name = s.ReplaceMagicVariables(pattern, original, role)
	}
	return SafeName(name) + "-" + id + ext
}

func normalizeMainImageQuality(quality int) int {
	if quality < 0 || quality > 100 {
		return DefaultCompressQuality
	}
	return quality
}

// decodeBytes inspects dimensions before choosing exactly one full decoder.
func (s *ImageService) decodeBytes(data []byte) (image.Image, string, error) {
	_, format, animated, err := inspectConfig(data)
	if err != nil {
		return nil, "", err
	}
	if animated {
		return nil, "", ErrUnsupportedFormat
	}
	img, err := s.decodeAs(data, format)
	return img, format, err
}

// decodeAs requires inspectConfig to have accepted data as a static image of this
// format: the pixel budget is enforced there.
func (s *ImageService) decodeAs(data []byte, format string) (image.Image, error) {
	if s.decodeRaster != nil {
		return s.decodeRaster(data, format)
	}
	var img image.Image
	var err error
	switch format {
	case "jpeg":
		img, err = jpeg.Decode(bytes.NewReader(data))
	case "png":
		img, err = png.Decode(bytes.NewReader(data))
	case "gif":
		img, err = gif.Decode(bytes.NewReader(data))
	case "webp":
		img, err = webp.Decode(bytes.NewReader(data))
	default:
		return nil, ErrUnsupportedFormat
	}
	if err != nil {
		return nil, fmt.Errorf("%w: invalid raster encoding", ErrUnsupportedFormat)
	}
	return applyOrientation(img, imageOrientation(data, format)), nil
}

func validWebPBitstream(chunk riffChunk) bool {
	_, _, _, err := webp.GetInfo(buildStaticFrameWebP(0, 0, nil, chunk))
	return err == nil
}

// convertToWebP 将图片转换为webp格式
func (s *ImageService) convertToWebP(img image.Image, quality int) ([]byte, error) {
	if quality < 0 || quality > 100 {
		return nil, fmt.Errorf("invalid quality: %d (must be 0-100)", quality)
	}

	var output bytes.Buffer
	if err := webp.Encode(&output, webpSource(img), &webp.Options{Quality: float32(quality)}); err != nil {
		return nil, fmt.Errorf("encode webp: %w", err)
	}

	return output.Bytes(), nil
}

// webpSource converts img to the pixel layout that webp.Encode would give it. The
// library does so through the color.Color of every pixel, which is several times slower.
func webpSource(img image.Image) image.Image {
	switch src := img.(type) {
	case *image.YCbCr:
		dst := webp.NewRGBImage(src.Rect)
		i := 0
		for y := src.Rect.Min.Y; y < src.Rect.Max.Y; y++ {
			for x := src.Rect.Min.X; x < src.Rect.Max.X; x++ {
				yi, ci := src.YOffset(x, y), src.COffset(x, y)
				dst.XPix[i], dst.XPix[i+1], dst.XPix[i+2] = color.YCbCrToRGB(src.Y[yi], src.Cb[ci], src.Cr[ci])
				i += 3
			}
		}
		return dst
	case *image.NRGBA:
		dst := image.NewRGBA(src.Rect)
		draw.Draw(dst, dst.Rect, src, src.Rect.Min, draw.Src)
		return dst
	default:
		return img
	}
}

// ValidateImage 验证图片格式和大小
func (s *ImageService) ValidateImage(
	header *multipart.FileHeader,
	allowedTypes []string,
	maxSize int64,
) error {
	// 检查文件大小
	if header.Size > maxSize {
		return fmt.Errorf("%w: max size %d bytes, got %d bytes",
			ErrFileTooLarge, maxSize, header.Size)
	}

	// 检查Content-Type
	mimeType := header.Header.Get("Content-Type")
	if mimeType == "" {
		return ErrMissingContentType
	}

	// 检查是否允许的类型
	if !slices.Contains(allowedTypes, mimeType) {
		return fmt.Errorf("%w: content type %s (allowed: %s)", ErrUnsupportedFormat,
			mimeType, strings.Join(allowedTypes, ", "))
	}

	return nil
}

// ValidateImageFile 验证图片文件
func ValidateImageFile(header *multipart.FileHeader, setting *models.Settings) error {
	allowedTypes := strings.Split(setting.AllowedTypes, ",")
	return ImageSvc.ValidateImage(header, allowedTypes, int64(setting.MaxFileSize))
}

// ReplaceMagicVariables 替换魔法变量
func (s *ImageService) ReplaceMagicVariables(pattern string, originalName string, role int) string {
	now := time.Now()

	// 基础时间变量
	pattern = strings.ReplaceAll(pattern, "{year}", now.Format("2006"))
	pattern = strings.ReplaceAll(pattern, "{month}", now.Format("01"))
	pattern = strings.ReplaceAll(pattern, "{moon}", now.Format("01"))
	pattern = strings.ReplaceAll(pattern, "{day}", now.Format("02"))
	pattern = strings.ReplaceAll(pattern, "{hour}", now.Format("15"))
	pattern = strings.ReplaceAll(pattern, "{minute}", now.Format("04"))
	pattern = strings.ReplaceAll(pattern, "{second}", now.Format("05"))

	// 角色变量
	roleStr := "user"
	if role == 1 {
		roleStr = "admin"
	}
	pattern = strings.ReplaceAll(pattern, "{role}", roleStr)

	// 随机变量
	if strings.Contains(pattern, "{random}") {
		pattern = strings.ReplaceAll(pattern, "{random}", mustObjectID())
	}

	// UUID变量
	if strings.Contains(pattern, "{uuid}") {
		pattern = strings.ReplaceAll(pattern, "{uuid}", mustObjectID())
	}

	// 原始文件名（不含扩展名）
	ext := filepath.Ext(originalName)
	nameWithoutExt := SafeName(strings.TrimSuffix(originalName, ext))
	pattern = strings.ReplaceAll(pattern, "{filename}", nameWithoutExt)

	return pattern
}

// mustObjectID panics rather than fall back to a predictable object identity.
func mustObjectID() string {
	id, err := NewObjectID()
	if err != nil {
		panic(err)
	}
	return id
}
