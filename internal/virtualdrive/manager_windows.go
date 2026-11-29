//go:build windows

package virtualdrive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"strconv"
	"sync"
	"time"

	"github.com/NithishKumar2772/TBox-Drive/internal/core/provider"
	"github.com/NithishKumar2772/TBox-Drive/internal/providers/terabox"
	"github.com/winfsp/go-winfsp"
	"github.com/winfsp/go-winfsp/gofs"
)

type Manager struct {
	mu         sync.Mutex
	mount      *winfsp.FileSystem
	filesystem *cloudFileSystem
	cancel     context.CancelFunc
	status     Status
}

func NewManager() *Manager {
	return &Manager{status: Status{Message: "Virtual drive is not mounted."}}
}

func (m *Manager) Mount(ctx context.Context, factory APIClientFactory, applicationRoot, cacheDir, mountpoint string) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx == nil {
		return m.status, errors.New("mount context is required")
	}
	if err := ctx.Err(); err != nil {
		return m.status, err
	}
	if m.mount != nil {
		return m.status, errors.New("TBox Drive virtual drive is already mounted")
	}
	mountpoint = strings.ToUpper(strings.TrimSpace(mountpoint))
	if len(mountpoint) != 2 || mountpoint[1] != ':' || mountpoint[0] < 'A' || mountpoint[0] > 'Z' {
		return m.status, errors.New("mount point must be a drive letter such as T:")
	}
	if factory == nil || strings.TrimSpace(applicationRoot) == "" {
		return m.status, errors.New("TeraBox account and application folder are required")
	}
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return m.status, fmt.Errorf("create virtual-drive cache: %w", err)
	}
	mountContext, cancel := context.WithCancel(ctx)
	fs := &cloudFileSystem{
		ctx: mountContext, api: factory, root: strings.TrimRight(applicationRoot, "/"),
		cacheDir: cacheDir,
		directoryCache: newDirectoryListCache(
			defaultDirectoryCacheCapacity,
			defaultDirectoryCacheBytes,
			defaultDirectoryCacheTTL,
			nil,
		),
		fileHydrations: newFileHydrationCache(defaultFileHydrationConcurrency),
	}
	behavior, err := gofs.NewOptions(fs, gofs.WithCaseInsensitive(true), gofs.WithProvideFileID(true))
	if err != nil {
		cancel()
		fs.close()
		return m.status, fmt.Errorf("initialize WinFsp filesystem: %w", err)
	}
	mounted, err := winfsp.Mount(behavior, mountpoint)
	if err != nil {
		cancel()
		fs.close()
		return m.status, fmt.Errorf("mount %s failed; install the WinFsp runtime and try again: %w", mountpoint, err)
	}
	m.mount, m.filesystem, m.cancel = mounted, fs, cancel
	m.status = Status{Mounted: true, Mountpoint: mountpoint, Provider: "TeraBox", Mode: "Hybrid prototype", Message: "TeraBox virtual drive mounted. Files are downloaded to the local cache when opened; edited files upload when closed."}
	return m.status, nil
}

func (m *Manager) Unmount() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Cancel provider operations before asking WinFsp to drain callbacks.
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	if m.filesystem != nil {
		m.filesystem.close()
		m.filesystem = nil
	}
	if m.mount != nil {
		m.mount.Unmount()
		m.mount = nil
	}
	m.status = Status{Mounted: false, Message: "Virtual drive is unmounted."}
	return m.status
}

func (m *Manager) GetStatus() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

type cloudFileSystem struct {
	ctx             context.Context
	api              APIClientFactory
	root             string
	cacheDir         string
	directoryCache   *directoryListCache
	fileHydrations   *fileHydrationCache
}

func (fs *cloudFileSystem) apiClient() (*terabox.APIClient, error) {
	return fs.apiClientFor(fs.ctx)
}

func (fs *cloudFileSystem) apiClientFor(ctx context.Context) (*terabox.APIClient, error) {
	return fs.api(ctx)
}

func (fs *cloudFileSystem) close() {
	if fs == nil {
		return
	}
	if fs.directoryCache != nil {
		fs.directoryCache.close()
	}
	if fs.fileHydrations != nil {
		fs.fileHydrations.close()
	}
}

func (fs *cloudFileSystem) remotePath(name string) (string, error) {
	rel, err := NormalizeVirtualPath(name)
	if err != nil { return "", err }
	if rel == "" { return fs.root + "/", nil }
	return path.Join(fs.root, rel), nil
}

func (fs *cloudFileSystem) list(remoteDir string) ([]provider.File, error) {
	if fs.directoryCache == nil {
		return fs.listRemote(fs.ctx, remoteDir)
	}
	return fs.directoryCache.getOrLoad(fs.ctx, remoteDir, func(ctx context.Context) ([]provider.File, error) {
		return fs.listRemote(ctx, remoteDir)
	})
}

func (fs *cloudFileSystem) listRemote(ctx context.Context, remoteDir string) ([]provider.File, error) {
	api, err := fs.apiClientFor(ctx)
	if err != nil {
		return nil, err
	}
	var all []provider.File
	for page := 1; page <= 1000; page++ {
		items, more, err := api.ListDirectory(ctx, remoteDir, page, 1000)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if !more {
			return all, nil
		}
	}
	return nil, errors.New("TeraBox directory exceeded the 1000-page safety limit")
}

// invalidateDirectoryCache discards all cached directory snapshots after a
// successful remote mutation. It also cancels and detaches active loads so an
// older provider response cannot repopulate the cache after invalidation.
func (fs *cloudFileSystem) invalidateDirectoryCache() {
	if fs != nil && fs.directoryCache != nil {
		fs.directoryCache.invalidateAll()
	}
}

func (fs *cloudFileSystem) lookup(name string) (provider.File, error) {
	remote, err := fs.remotePath(name)
	if err != nil { return provider.File{}, err }
	if remote == fs.root + "/" {
		return provider.File{ID: "root", Name: "", Path: remote, IsDirectory: true, ModifiedAt: time.Now()}, nil
	}
	parent := path.Dir(remote)
	items, err := fs.list(parent)
	if err != nil { return provider.File{}, err }
	for _, item := range items {
		if strings.EqualFold(strings.TrimRight(item.Path, "/"), strings.TrimRight(remote, "/")) {
			return item, nil
		}
	}
	return provider.File{}, os.ErrNotExist
}

func (fs *cloudFileSystem) Stat(name string) (os.FileInfo, error) {
	item, err := fs.lookup(name)
	if err != nil { return nil, err }
	return cloudInfo{file: item}, nil
}

func (fs *cloudFileSystem) Mkdir(name string, perm os.FileMode) error {
	return ErrFolderCreateUnsupported
}

func (fs *cloudFileSystem) Remove(name string) error {
	remote, err := fs.remotePath(name)
	if err != nil {
		return err
	}
	if remote == fs.root+"/" {
		return errors.New("the TeraBox application root cannot be deleted")
	}
	item, err := fs.lookup(name)
	if err != nil {
		return err
	}
	api, err := fs.apiClient()
	if err != nil {
		return err
	}
	if err := api.DeletePath(fs.ctx, item.Path); err != nil {
		return err
	}
	fs.invalidateDirectoryCache()
	return nil
}

func (fs *cloudFileSystem) Rename(source, target string) error {
	src, err := fs.remotePath(source)
	if err != nil {
		return err
	}
	item, err := fs.lookup(source)
	if err != nil {
		return err
	}
	src = item.Path
	dst, err := fs.remotePath(target)
	if err != nil {
		return err
	}
	if src == fs.root+"/" || dst == fs.root+"/" {
		return errors.New("the TeraBox application root cannot be renamed")
	}
	api, err := fs.apiClient()
	if err != nil {
		return err
	}
	if path.Dir(src) == path.Dir(dst) {
		err = api.Rename(fs.ctx, src, path.Base(dst))
	} else {
		err = api.Move(fs.ctx, src, path.Dir(dst), path.Base(dst))
	}
	if err == nil {
		fs.invalidateDirectoryCache()
	}
	return err
}

func (fs *cloudFileSystem) OpenFile(name string, flag int, perm os.FileMode) (gofs.File, error) {
	remote, err := fs.remotePath(name)
	if err != nil { return nil, err }
	item, lookupErr := fs.lookup(name)
	exists := lookupErr == nil
	if exists && item.Path != "" { remote = item.Path }
	if lookupErr != nil && !errors.Is(lookupErr, os.ErrNotExist) { return nil, lookupErr }
	writing := flag&(os.O_WRONLY|os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_TRUNC) != 0
	if exists && item.IsDirectory {
		if writing { return nil, errors.New("cannot open a directory for writing") }
		children, err := fs.list(remote)
		if err != nil { return nil, err }
		infos := make([]os.FileInfo, 0, len(children))
		for _, child := range children { infos = append(infos, cloudInfo{file: child}) }
		return &cloudHandle{info: cloudInfo{file: item}, entries: infos}, nil
	}
	if !exists && flag&os.O_CREATE == 0 { return nil, os.ErrNotExist }
	if !exists && flag&os.O_EXCL == 0 && flag&os.O_CREATE == 0 { return nil, os.ErrNotExist }
	if exists && flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0 { return nil, os.ErrExist }

	var localPath string
	if exists && flag&os.O_TRUNC == 0 {
		localPath, err = fs.ensureCached(item)
		if err != nil { return nil, err }
	} else {
		tmp, createErr := os.CreateTemp(fs.cacheDir, "pending-*")
		if createErr != nil { return nil, createErr }
		localPath = tmp.Name()
		if closeErr := tmp.Close(); closeErr != nil { return nil, closeErr }
	}
	openFlags := flag
	if writing { openFlags |= os.O_CREATE }
	if !exists { if err := os.Remove(localPath); err != nil && !errors.Is(err, os.ErrNotExist) { return nil, err } }
	file, err := os.OpenFile(localPath, openFlags, perm)
	if err != nil { return nil, err }
	info := cloudInfo{file: item}
	if !exists {
		info = cloudInfo{file: provider.File{Name: path.Base(remote), Path: remote, ModifiedAt: time.Now()}}
	}
	return &cloudHandle{file: file, info: info, filesystem: fs, remotePath: remote, dirty: writing, overwrite: exists}, nil
}

func (fs *cloudFileSystem) ensureCached(item provider.File) (string, error) {
	key := fmt.Sprintf("%s:%d:%d", item.ID, item.Size, item.ModifiedAt.Unix())
	sum := sha256.Sum256([]byte(key))
	local := filepath.Join(fs.cacheDir, hex.EncodeToString(sum[:]))

	lookup := func() (string, bool) {
		stat, err := os.Stat(local)
		if err != nil || stat.Size() != item.Size {
			return "", false
		}
		return local, true
	}
	// A complete local copy is independently usable and should remain available
	// even when this filesystem has no live provider context (for example during
	// shutdown or when validating cache recovery in tests).
	if cached, found := lookup(); found {
		return cached, nil
	}
	if stat, err := os.Stat(local); err == nil {
		if stat.Size() != item.Size {
			return "", fmt.Errorf("local cache for %q differs from cloud size; preserving it instead of overwriting possible unsynced changes", item.Name)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect virtual-drive cache: %w", err)
	}
	loader := func(ctx context.Context) (string, error) {
		if stat, err := os.Stat(local); err == nil {
			if stat.Size() == item.Size {
				return local, nil
			}
			// A size mismatch can indicate a locally edited file whose previous
			// upload failed. Never delete that only remaining copy automatically.
			return "", fmt.Errorf("local cache for %q differs from cloud size; preserving it instead of overwriting possible unsynced changes", item.Name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect virtual-drive cache: %w", err)
		}

		api, err := fs.apiClientFor(ctx)
		if err != nil {
			return "", err
		}
		body, err := api.Download(ctx, item.ID)
		if err != nil {
			return "", err
		}
		defer body.Close()

		tmp, err := os.CreateTemp(fs.cacheDir, "download-*")
		if err != nil {
			return "", err
		}
		tmpName := tmp.Name()
		ok := false
		defer func() {
			_ = tmp.Close()
			if !ok {
				_ = os.Remove(tmpName)
			}
		}()

		written, err := io.Copy(tmp, body)
		if err != nil {
			return "", fmt.Errorf("cache TeraBox file: %w", err)
		}
		if item.Size > 0 && written != item.Size {
			return "", fmt.Errorf("download size mismatch: expected %d bytes, received %d", item.Size, written)
		}
		if err := tmp.Sync(); err != nil {
			return "", err
		}
		if err := tmp.Close(); err != nil {
			return "", err
		}
		if err := os.Rename(tmpName, local); err != nil {
			// Another stale/abandoned loader for the same immutable revision may
			// have won the atomic rename. Accept it only after size verification.
			if stat, statErr := os.Stat(local); statErr == nil && stat.Size() == item.Size {
				ok = true
				return local, nil
			}
			return "", err
		}
		ok = true
		return local, nil
	}

	return fs.fileHydrations.getOrLoad(fs.ctx, key, lookup, loader)
}

type cloudInfo struct { file provider.File }
func (i cloudInfo) Name() string { return i.file.Name }
func (i cloudInfo) Size() int64 { return i.file.Size }
func (i cloudInfo) Mode() os.FileMode { if i.file.IsDirectory { return os.ModeDir|0755 }; return 0644 }
func (i cloudInfo) ModTime() time.Time { if i.file.ModifiedAt.IsZero() { return time.Unix(0,0) }; return i.file.ModifiedAt }
func (i cloudInfo) IsDir() bool { return i.file.IsDirectory }
func (i cloudInfo) Sys() any { return nil }
func (i cloudInfo) FileID() uint64 { id, _ := strconv.ParseUint(i.file.ID, 10, 64); return id }

type cloudHandle struct {
	file *os.File
	info cloudInfo
	filesystem *cloudFileSystem
	remotePath string
	dirty bool
	overwrite bool
	entries []os.FileInfo
	index int
	closed bool
	invalidateCache bool
	mu sync.Mutex
}

func (h *cloudHandle) Read(p []byte) (int,error) {
	h.mu.Lock(); defer h.mu.Unlock()
	if h.closed{return 0,os.ErrClosed}; if h.file==nil{return 0,errors.New("cannot read a directory")}; return h.file.Read(p)
}
func (h *cloudHandle) Write(p []byte) (int,error) {
	h.mu.Lock(); defer h.mu.Unlock()
	if h.closed{return 0,os.ErrClosed}; if h.file==nil{return 0,errors.New("cannot write a directory")}
	n,err:=h.file.Write(p); if n>0{h.dirty=true}; return n,err
}
func (h *cloudHandle) ReadAt(p []byte, off int64) (int,error) {
	h.mu.Lock(); defer h.mu.Unlock()
	if h.closed{return 0,os.ErrClosed}; if h.file==nil{return 0,errors.New("cannot read a directory")}; return h.file.ReadAt(p,off)
}
func (h *cloudHandle) WriteAt(p []byte, off int64) (int,error) {
	h.mu.Lock(); defer h.mu.Unlock()
	if h.closed{return 0,os.ErrClosed}; if h.file==nil{return 0,errors.New("cannot write a directory")}
	n,err:=h.file.WriteAt(p,off); if n>0{h.dirty=true}; return n,err
}
func (h *cloudHandle) Seek(off int64, whence int) (int64,error) {
	h.mu.Lock(); defer h.mu.Unlock()
	if h.closed{return 0,os.ErrClosed}; if h.file==nil{return 0,errors.New("cannot seek a directory")}; return h.file.Seek(off,whence)
}
func (h *cloudHandle) Stat() (os.FileInfo,error) {
	h.mu.Lock(); defer h.mu.Unlock()
	if h.closed{return nil,os.ErrClosed}; if h.file!=nil { return h.file.Stat() }; return h.info,nil
}
func (h *cloudHandle) Sync() error {
	h.mu.Lock(); defer h.mu.Unlock()
	if h.closed{return os.ErrClosed}; if h.file==nil{return nil}; if err:=h.file.Sync();err!=nil{return err}; return h.uploadIfDirty()
}
func (h *cloudHandle) Truncate(size int64) error {
	h.mu.Lock(); defer h.mu.Unlock()
	if h.closed{return os.ErrClosed}; if h.file==nil{return errors.New("cannot truncate a directory")}
	if err:=h.file.Truncate(size);err!=nil{return err};h.dirty=true;return nil
}
func (h *cloudHandle) Readdir(count int) ([]os.FileInfo,error) {
	h.mu.Lock(); defer h.mu.Unlock()
	if h.closed{return nil,os.ErrClosed}; if h.file!=nil{return nil,errors.New("not a directory")}
	if h.index>=len(h.entries){return nil,io.EOF}
	end:=len(h.entries);if count>0&&end-h.index>count{end=h.index+count}
	result:=append([]os.FileInfo(nil),h.entries[h.index:end]...);h.index=end
	if count>0&&len(result)<count{return result,io.EOF}
	return result,nil
}
func (h *cloudHandle) uploadIfDirty() error {
	if !h.dirty || h.file == nil || h.filesystem == nil {
		return nil
	}
	if err := h.file.Sync(); err != nil {
		return err
	}
	api, err := h.filesystem.apiClient()
	if err != nil {
		return err
	}
	policy := 0
	if h.overwrite {
		policy = 3
	}
	if _, err := api.UploadFile(h.filesystem.ctx, h.file.Name(), h.remotePath, terabox.UploadOptions{RenamePolicy: &policy}); err != nil {
		return fmt.Errorf("upload edited virtual-drive file: %w", err)
	}
	h.dirty = false
	h.overwrite = true
	h.invalidateCache = true
	h.filesystem.invalidateDirectoryCache()
	return nil
}
func (h *cloudHandle) Close() error {
	h.mu.Lock();defer h.mu.Unlock()
	if h.closed{return nil};h.closed=true
	uploadErr:=h.uploadIfDirty()
	var closeErr error
	localPath := ""
	if h.file!=nil { localPath = h.file.Name(); closeErr = h.file.Close() }
	if h.invalidateCache && localPath != "" { _ = os.Remove(localPath) }
	if uploadErr!=nil{return uploadErr};return closeErr
}

var _ gofs.FileSystem = (*cloudFileSystem)(nil)
var _ gofs.File = (*cloudHandle)(nil)
var _ os.FileInfo = cloudInfo{}
