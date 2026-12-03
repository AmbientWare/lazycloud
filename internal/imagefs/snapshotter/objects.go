package snapshotter

import (
	"container/list"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/AmbientWare/lazycloud/internal/pick"
)

type objectSource interface {
	frameSource
	object() objectInfo
}

type objectInfo struct {
	size     int64
	modified time.Time
	link     string
}

type storedObject struct {
	key         string
	path        string
	info        objectInfo
	cacheLocked struct {
		frames  []bool
		present int
		stored  int64
		used    time.Time
		linked  bool
		elem    *list.Element
	}
}

func newStoredObject(key, path string, info objectInfo) *storedObject {
	o := &storedObject{key: key, path: path, info: info}
	o.cacheLocked.frames = make([]bool, o.frameCount())
	o.cacheLocked.used = time.Now()
	return o
}

func (o *storedObject) frameCount() int { return int(pick.CeilDiv(o.info.size, volumeFrame)) }

func (o *storedObject) complete() bool { return o.cacheLocked.present == len(o.cacheLocked.frames) }

type victims struct {
	frames  []*cachedFrame
	objects []*storedObject
}

func (c *frameCache) objectFrame(k frameKey) (path string, n int, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o := c.objects[k.object]
	if o == nil || k.frame >= len(o.cacheLocked.frames) || !o.cacheLocked.frames[k.frame] {
		return "", 0, false
	}
	o.cacheLocked.used = time.Now()
	c.objectList.MoveToFront(o.cacheLocked.elem)
	return o.path, int(min(volumeFrame, o.info.size-int64(k.frame)*volumeFrame)), true
}

func (c *frameCache) storeObjectFrame(src objectSource, k frameKey, data []byte) error {
	info := src.object()
	c.mu.Lock()
	o := c.objects[k.object]
	if o != nil {
		o.cacheLocked.used = time.Now()
		c.objectList.MoveToFront(o.cacheLocked.elem)
	}
	evicted := c.evictLocked(victims{}, int64(len(data)), o)
	c.mu.Unlock()
	c.remove(evicted)
	if o == nil {
		file, err := os.CreateTemp(c.dir, "object-")
		if err != nil {
			return fmt.Errorf("store object: %w", err)
		}
		if err = file.Chmod(0o644); err == nil {
			err = file.Truncate(info.size)
		}
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(file.Name())
			return fmt.Errorf("store object: %w", err)
		}
		o = newStoredObject(k.object, file.Name(), info)
		c.mu.Lock()
		if other := c.objects[k.object]; other != nil {
			c.mu.Unlock()
			_ = os.Remove(file.Name())
			o = other
		} else {
			o.cacheLocked.elem = c.objectList.PushFront(o)
			c.objects[k.object] = o
			c.mu.Unlock()
		}
	}
	if k.frame >= o.frameCount() {
		return fmt.Errorf("store object: frame %d of %s is past its %d frames", k.frame, k.object, o.frameCount())
	}
	file, err := os.OpenFile(o.path, os.O_WRONLY, 0) //nolint:gosec // a file of the cache
	if err != nil {
		return fmt.Errorf("store object frame: %w", err)
	}
	_, err = file.WriteAt(data, int64(k.frame)*volumeFrame)
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("store object frame: %w", err)
	}
	c.mu.Lock()
	if c.objects[k.object] != o || o.cacheLocked.frames[k.frame] {
		c.mu.Unlock()
		return nil
	}
	o.cacheLocked.frames[k.frame] = true
	o.cacheLocked.present++
	o.cacheLocked.stored += int64(len(data))
	o.cacheLocked.used = time.Now()
	c.used += int64(len(data))
	c.free -= int64(len(data))
	complete := o.complete() && o.info.link != "" && !o.cacheLocked.linked
	c.mu.Unlock()
	if complete {
		if err := c.linkObject(o); err != nil {
			c.log.Warn("linking a complete volume object failed", "object", o.key, "error", err)
		}
	}
	return nil
}

func (c *frameCache) linkObject(o *storedObject) error {
	link := o.info.link
	c.mu.Lock()
	if c.objects[o.key] != o {
		c.mu.Unlock()
		return nil
	}
	if other := c.links[link]; other != nil && other != o {
		other.cacheLocked.linked = false
	}
	c.links[link] = o
	o.cacheLocked.linked = true
	c.mu.Unlock()
	defer c.lockLinkTreeBeforeCache()()
	if !c.holdsLink(o) {
		return nil
	}
	if err := os.Chtimes(o.path, o.info.modified, o.info.modified); err != nil {
		return fmt.Errorf("set the file's time: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil { //nolint:gosec // Workloads read the tree.
		return fmt.Errorf("make the link's directory: %w", err)
	}
	tmp := link + ".linking"
	_ = os.Remove(tmp)
	if err := os.Link(o.path, tmp); err != nil {
		return fmt.Errorf("link the file: %w", err)
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("place the link: %w", err)
	}
	return nil
}

func (c *frameCache) lockLinkTreeBeforeCache() (unlock func()) {
	c.linkMu.Lock()
	return c.linkMu.Unlock
}

func (c *frameCache) holdsLink(o *storedObject) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.links[o.info.link] == o
}

func (c *frameCache) unlink(o *storedObject) {
	defer c.lockLinkTreeBeforeCache()()
	c.mu.Lock()
	held := c.links[o.info.link] == o
	if held {
		delete(c.links, o.info.link)
		o.cacheLocked.linked = false
	}
	c.mu.Unlock()
	if !held {
		return
	}
	if err := os.Remove(o.info.link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.log.Warn("removing a volume object's link failed", "link", o.info.link, "error", err)
	}
}

func (c *frameCache) dropLink(link, version string) {
	c.mu.Lock()
	o := c.links[link]
	c.mu.Unlock()
	if o != nil && o.key != version {
		c.unlink(o)
	}
}

func (c *frameCache) unlistObjectLocked(o *storedObject) {
	c.objectList.Remove(o.cacheLocked.elem)
	delete(c.objects, o.key)
	c.used -= o.cacheLocked.stored
}

func (c *frameCache) removeObject(o *storedObject) int64 {
	if o.info.link != "" {
		c.unlink(o)
	}
	if err := os.Remove(o.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.log.Warn("evicting a volume object failed", "object", o.key, "error", err)
	}
	return o.cacheLocked.stored
}

func clearLinks(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // Workloads read the tree.
		return fmt.Errorf("create volume link tree: %w", err)
	}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Remove(path) //nolint:gosec // the snapshotter alone writes the tree
	})
	if err != nil {
		return fmt.Errorf("clear volume link tree: %w", err)
	}
	return nil
}

func (c *frameCache) touchObject(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o := c.objects[key]; o != nil {
		o.cacheLocked.used = time.Now()
		c.objectList.MoveToFront(o.cacheLocked.elem)
	}
}

func (c *frameCache) canStore(n int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.free-n >= c.reserve
}
