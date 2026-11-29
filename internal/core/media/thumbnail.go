// Package media contains provider-neutral media processing.
package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"math"
	"strings"

	"github.com/NithishKumar2772/TBox-Drive/internal/core/cache"
	"github.com/NithishKumar2772/TBox-Drive/internal/core/provider"
)

const (
	DefaultThumbnailMaxEdge = 512
	MaxThumbnailSourceBytes = 30 << 20
	MaxThumbnailSourcePixels = 16 << 20
	MaxThumbnailOutputBytes = 4 << 20
)

var (
	ErrThumbnailSourceTooLarge = errors.New("thumbnail source exceeds the configured byte limit")
	ErrThumbnailDimensionsTooLarge = errors.New("thumbnail source dimensions exceed the configured pixel limit")
	ErrThumbnailFormatUnsupported = errors.New("thumbnail source format is unsupported")
	ErrThumbnailCacheKeyRequired = errors.New("thumbnail cache key is required")
)

// Thumbnail contains a bounded PNG rendition. Data is caller-owned and may be
// modified without affecting other in-flight waiters or the persistent cache.
type Thumbnail struct {
	Data []byte
	ContentType string
}

// Thumbnailer creates small PNG previews from a caller-supplied stream. The
// caller owns provider authorization and opening the stream; this package only
// performs bounded decoding, resizing, caching and request coalescing.
type Thumbnailer struct {
	cache *cache.DiskCache
	loads *cache.Coalescer[string, Thumbnail]
	maxEdge int
	maxSourceBytes int64
	maxPixels int64
}

func NewThumbnailer(diskCache *cache.DiskCache, maxConcurrent int) *Thumbnailer {
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}
	return &Thumbnailer{
		cache: diskCache,
		loads: cache.NewCoalescer[string, Thumbnail](maxConcurrent),
		maxEdge: DefaultThumbnailMaxEdge,
		maxSourceBytes: MaxThumbnailSourceBytes,
		maxPixels: MaxThumbnailSourcePixels,
	}
}

// FileCacheKey binds a thumbnail to provider, account, file identity and
// source revision so a replacement cannot silently reuse an older preview.
func FileCacheKey(providerID, accountID string, file provider.File) (string, error) {
	providerID = strings.TrimSpace(providerID)
	accountID = strings.TrimSpace(accountID)
	if providerID == "" || accountID == "" || strings.TrimSpace(file.ID) == "" {
		return "", ErrThumbnailCacheKeyRequired
	}
	if file.IsDirectory {
		return "", errors.New("directories do not have image thumbnails")
	}
	if file.Size < 0 {
		return "", errors.New("file size cannot be negative")
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d\x00%s",
		providerID,
		accountID,
		file.ID,
		file.Size,
		file.ModifiedAt.UTC().UnixNano(),
		file.ETag,
	), nil
}

// Get returns a cached thumbnail or generates it from openSource. Requests
// sharing a key join one provider stream; callers can cancel independently.
// openSource must return a readable stream and must not expose credentials.
func (t *Thumbnailer) Get(
	ctx context.Context,
	key string,
	openSource func(context.Context) (io.ReadCloser, error),
) (Thumbnail, error) {
	if ctx == nil {
		return Thumbnail{}, cache.ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return Thumbnail{}, err
	}
	if t == nil || t.loads == nil {
		return Thumbnail{}, errors.New("thumbnail service is unavailable")
	}
	if strings.TrimSpace(key) == "" {
		return Thumbnail{}, ErrThumbnailCacheKeyRequired
	}
	if openSource == nil {
		return Thumbnail{}, errors.New("thumbnail source loader is required")
	}

	value, err := t.loads.Load(
		ctx,
		context.WithoutCancel(ctx),
		key,
		func() (Thumbnail, bool) {
			if t.cache == nil {
				return Thumbnail{}, false
			}
			data, found := t.cache.GetLimited(key, MaxThumbnailOutputBytes)
			if !found || !validCachedThumbnail(data, t.maxEdge) {
				return Thumbnail{}, false
			}
			return Thumbnail{Data: data, ContentType: "image/png"}, true
		},
		func(loadContext context.Context) (Thumbnail, error) {
			body, err := openSource(loadContext)
			if err != nil {
				return Thumbnail{}, err
			}
			if body == nil {
				return Thumbnail{}, errors.New("thumbnail source loader returned an empty stream")
			}
			defer body.Close()
			return t.generate(loadContext, body)
		},
		func(result Thumbnail) {
			if t.cache != nil {
				// The preview remains useful even if the disposable cache is
				// full, disabled or temporarily unwritable.
				_ = t.cache.Put(key, result.Data)
			}
		},
	)
	if err != nil {
		return Thumbnail{}, err
	}
	return Thumbnail{Data: append([]byte(nil), value.Data...), ContentType: value.ContentType}, nil
}

// Close cancels in-flight image generation. It does not delete persistent
// previews, which are disposable cache data and may be reused next launch.
func (t *Thumbnailer) Close() {
	if t != nil && t.loads != nil {
		t.loads.Close(context.Canceled)
	}
}

func (t *Thumbnailer) generate(ctx context.Context, source io.Reader) (Thumbnail, error) {
	if source == nil {
		return Thumbnail{}, errors.New("thumbnail source is required")
	}
	data, err := io.ReadAll(io.LimitReader(source, t.maxSourceBytes+1))
	if err != nil {
		return Thumbnail{}, fmt.Errorf("read thumbnail source: %w", err)
	}
	if int64(len(data)) > t.maxSourceBytes {
		return Thumbnail{}, ErrThumbnailSourceTooLarge
	}
	if len(data) == 0 {
		return Thumbnail{}, errors.New("thumbnail source is empty")
	}
	if err := ctx.Err(); err != nil {
		return Thumbnail{}, err
	}

	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return Thumbnail{}, fmt.Errorf("decode image header: %w", err)
	}
	if format != "jpeg" && format != "png" && format != "gif" {
		return Thumbnail{}, fmt.Errorf("%w: %s", ErrThumbnailFormatUnsupported, format)
	}
	if config.Width <= 0 || config.Height <= 0 ||
		int64(config.Width) > t.maxPixels || int64(config.Height) > t.maxPixels ||
		int64(config.Width) > math.MaxInt64/int64(config.Height) ||
		int64(config.Width)*int64(config.Height) > t.maxPixels {
		return Thumbnail{}, ErrThumbnailDimensionsTooLarge
	}

	decoded, decodedFormat, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return Thumbnail{}, fmt.Errorf("decode image: %w", err)
	}
	if decodedFormat != format {
		return Thumbnail{}, errors.New("image format changed between header inspection and decode")
	}
	if err := ctx.Err(); err != nil {
		return Thumbnail{}, err
	}

	resized := resizeNearest(decoded, t.maxEdge)
	var output bytes.Buffer
	encoder := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := encoder.Encode(&output, resized); err != nil {
		return Thumbnail{}, fmt.Errorf("encode thumbnail: %w", err)
	}
	if output.Len() == 0 || output.Len() > MaxThumbnailOutputBytes {
		return Thumbnail{}, errors.New("generated thumbnail exceeds the output byte limit")
	}
	if err := ctx.Err(); err != nil {
		return Thumbnail{}, err
	}
	return Thumbnail{Data: output.Bytes(), ContentType: "image/png"}, nil
}

func validCachedThumbnail(data []byte, maxEdge int) bool {
	if len(data) == 0 || len(data) > MaxThumbnailOutputBytes {
		return false
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "png" || config.Width <= 0 || config.Height <= 0 {
		return false
	}
	return config.Width <= maxEdge && config.Height <= maxEdge &&
		int64(config.Width)*int64(config.Height) <= int64(maxEdge)*int64(maxEdge)
}

func resizeNearest(source image.Image, maxEdge int) *image.NRGBA {
	bounds := source.Bounds()
	sourceWidth, sourceHeight := bounds.Dx(), bounds.Dy()
	targetWidth, targetHeight := sourceWidth, sourceHeight
	largest := max(sourceWidth, sourceHeight)
	if largest > maxEdge {
		scale := float64(maxEdge) / float64(largest)
		targetWidth = max(1, int(math.Round(float64(sourceWidth)*scale)))
		targetHeight = max(1, int(math.Round(float64(sourceHeight)*scale)))
	}
	target := image.NewNRGBA(image.Rect(0, 0, targetWidth, targetHeight))
	for y := 0; y < targetHeight; y++ {
		sourceY := bounds.Min.Y + y*sourceHeight/targetHeight
		for x := 0; x < targetWidth; x++ {
			sourceX := bounds.Min.X + x*sourceWidth/targetWidth
			pixel := color.NRGBAModel.Convert(source.At(sourceX, sourceY)).(color.NRGBA)
			target.SetNRGBA(x, y, pixel)
		}
	}
	return target
}
