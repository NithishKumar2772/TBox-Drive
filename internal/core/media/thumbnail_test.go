package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NithishKumar2772/TBox-Drive/internal/core/cache"
	"github.com/NithishKumar2772/TBox-Drive/internal/core/provider"
)

func TestThumbnailerGeneratesBoundedPNGAndCachesByKey(t *testing.T) {
	source := testThumbnailImage(t, 900, 450)
	disk := cache.NewDiskCache(t.TempDir(), 1<<20)
	thumbnailer := NewThumbnailer(disk, 2)
	defer thumbnailer.Close()

	var opens atomic.Int32
	open := func(context.Context) (io.ReadCloser, error) {
		opens.Add(1)
		return io.NopCloser(bytes.NewReader(source)), nil
	}
	first, err := thumbnailer.Get(context.Background(), "terabox/account/file/rev1", open)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(first.Data))
	if err != nil {
		t.Fatalf("decode thumbnail config: %v", err)
	}
	if format != "png" || config.Width != 512 || config.Height != 256 {
		t.Fatalf("thumbnail = %s %dx%d, want png 512x256", format, config.Width, config.Height)
	}
	if first.ContentType != "image/png" {
		t.Fatalf("ContentType = %q, want image/png", first.ContentType)
	}
	first.Data[0] = 0
	second, err := thumbnailer.Get(context.Background(), "terabox/account/file/rev1", open)
	if err != nil {
		t.Fatalf("Get() from cache error = %v", err)
	}
	if second.Data[0] != 0x89 {
		t.Fatal("returned bytes share mutable storage with a previous caller")
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("source opens = %d, want 1", got)
	}
}

func TestThumbnailerSupportsJPEGAndRejectsUnsupportedFormats(t *testing.T) {
	imageData := image.NewRGBA(image.Rect(0, 0, 24, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 24; x++ {
			imageData.Set(x, y, color.RGBA{R: uint8(x * 8), G: uint8(y * 12), B: 40, A: 255})
		}
	}
	var jpegBytes bytes.Buffer
	if err := jpeg.Encode(&jpegBytes, imageData, &jpeg.Options{Quality: 82}); err != nil {
		t.Fatal(err)
	}
	thumbnailer := NewThumbnailer(nil, 1)
	defer thumbnailer.Close()
	got, err := thumbnailer.Get(context.Background(), "jpeg-key", func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(jpegBytes.Bytes())), nil
	})
	if err != nil {
		t.Fatalf("JPEG thumbnail error = %v", err)
	}
	if _, format, err := image.DecodeConfig(bytes.NewReader(got.Data)); err != nil || format != "png" {
		t.Fatalf("JPEG thumbnail output format = %q, error %v; want PNG", format, err)
	}
	_, err = thumbnailer.Get(context.Background(), "unsupported-key", func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("not an image"))), nil
	})
	if err == nil {
		t.Fatal("unsupported input was accepted")
	}
}

func TestThumbnailerRejectsOversizedSourceAndDecompressionBomb(t *testing.T) {
	thumbnailer := NewThumbnailer(nil, 1)
	defer thumbnailer.Close()
	thumbnailer.maxSourceBytes = 16
	_, err := thumbnailer.Get(context.Background(), "large", func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{1}, 17))), nil
	})
	if !errors.Is(err, ErrThumbnailSourceTooLarge) {
		t.Fatalf("oversized source error = %v, want ErrThumbnailSourceTooLarge", err)
	}

	thumbnailer.maxSourceBytes = 1024
	header := pngHeaderOnly(10000, 10000)
	_, err = thumbnailer.Get(context.Background(), "bomb", func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(header)), nil
	})
	if !errors.Is(err, ErrThumbnailDimensionsTooLarge) {
		t.Fatalf("oversized dimensions error = %v, want ErrThumbnailDimensionsTooLarge", err)
	}
}

func TestThumbnailerCoalescesConcurrentSourceReads(t *testing.T) {
	thumbnailer := NewThumbnailer(nil, 2)
	defer thumbnailer.Close()
	source := testThumbnailImage(t, 64, 32)
	started := make(chan struct{})
	release := make(chan struct{})
	var opens atomic.Int32
	open := func(ctx context.Context) (io.ReadCloser, error) {
		opens.Add(1)
		close(started)
		select {
		case <-release:
			return io.NopCloser(bytes.NewReader(source)), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	first := make(chan error, 1)
	go func() {
		_, err := thumbnailer.Get(context.Background(), "same", open)
		first <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("source loader did not start")
	}
	second := make(chan error, 1)
	go func() {
		_, err := thumbnailer.Get(context.Background(), "same", open)
		second <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for thumbnailer.loads.Waiters("same") != 2 {
		if time.Now().After(deadline) {
			t.Fatal("second thumbnail request did not join the in-flight load")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	for _, result := range []<-chan error{first, second} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatalf("coalesced thumbnail error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("coalesced thumbnail request timed out")
		}
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("source opens = %d, want one shared read", got)
	}
}

func TestThumbnailerFileCacheKeyIncludesAccountAndRevision(t *testing.T) {
	file := provider.File{ID: "123", Name: "photo.png", Size: 100, ModifiedAt: time.Unix(100, 0), ETag: "etag-a"}
	first, err := FileCacheKey("terabox", "account-1", file)
	if err != nil {
		t.Fatal(err)
	}
	same, err := FileCacheKey("terabox", "account-1", file)
	if err != nil {
		t.Fatal(err)
	}
	otherAccount, _ := FileCacheKey("terabox", "account-2", file)
	file.ETag = "etag-b"
	otherRevision, _ := FileCacheKey("terabox", "account-1", file)
	if first != same {
		t.Fatal("identical file revision produced different cache keys")
	}
	if first == otherAccount || first == otherRevision {
		t.Fatal("cache key did not separate accounts or file revisions")
	}
}

func TestThumbnailerValidatesInputsAndNilCache(t *testing.T) {
	thumbnailer := NewThumbnailer(nil, 1)
	defer thumbnailer.Close()
	if _, err := thumbnailer.Get(nil, "key", func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("x"))), nil
	}); !errors.Is(err, cache.ErrNilContext) {
		t.Fatalf("nil context error = %v, want ErrNilContext", err)
	}
	if _, err := thumbnailer.Get(context.Background(), "", func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("x"))), nil
	}); !errors.Is(err, ErrThumbnailCacheKeyRequired) {
		t.Fatalf("empty key error = %v, want ErrThumbnailCacheKeyRequired", err)
	}
	if _, err := thumbnailer.Get(context.Background(), "key", nil); err == nil {
		t.Fatal("nil loader was accepted")
	}
	if _, err := thumbnailer.Get(context.Background(), "key", func(context.Context) (io.ReadCloser, error) {
		return nil, nil
	}); err == nil {
		t.Fatal("nil source reader was accepted")
	}
	if _, err := thumbnailer.Get(context.Background(), "bad", func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(pngHeaderOnly(0, 0))), nil
	}); err == nil {
		t.Fatal("invalid zero-dimension PNG was accepted")
	}
}

func TestThumbnailerClosesActiveSourceAfterCancellation(t *testing.T) {
	thumbnailer := NewThumbnailer(nil, 1)
	started := make(chan struct{})
	canceled := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := thumbnailer.Get(ctx, "cancel", func(loadCtx context.Context) (io.ReadCloser, error) {
			close(started)
			<-loadCtx.Done()
			close(canceled)
			return nil, loadCtx.Err()
		})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("thumbnail loader did not start")
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("shared loader did not receive cancellation")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Get() error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("thumbnail request did not return after cancellation")
	}
	thumbnailer.Close()
}

func testThumbnailImage(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 128, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func pngHeaderOnly(width, height uint32) []byte {
	header := make([]byte, 33)
	copy(header[:8], []byte{137, 80, 78, 71, 13, 10, 26, 10})
	binary.BigEndian.PutUint32(header[8:12], 13)
	copy(header[12:16], "IHDR")
	binary.BigEndian.PutUint32(header[16:20], width)
	binary.BigEndian.PutUint32(header[20:24], height)
	header[24] = 8
	header[25] = 6
	header[26] = 0
	header[27] = 0
	header[28] = 0
	crc := crc32.ChecksumIEEE(header[12:29])
	binary.BigEndian.PutUint32(header[29:33], crc)
	return header
}
