package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

type entry struct {
	ID      string    `json:"file_id"`
	URL     string    `json:"download_url"`
	Written time.Time `json:"written_at"`
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	MtimeNS int64     `json:"mtime_ns"`
}

func (g *gateway) cacheKey(info os.FileInfo, path string) string {
	fingerprint := sha256.Sum256([]byte(g.key))
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%d\x00%s\x00%x", path, info.Size(), info.ModTime().UnixNano(), g.root, fingerprint[:8])))
}

type cache map[string]entry

func readCache() (cache, string, error) {
	dir, err := cacheDir()
	if err != nil {
		return nil, "", errors.New("Cannot locate upload cache")
	}
	path := filepath.Join(dir, appName, "uploads.json")
	c := cache{}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return c, path, nil
	}
	if err != nil || json.Unmarshal(data, &c) != nil || c == nil {
		return nil, "", errors.New("Cannot read uploads.json")
	}
	for k, e := range c {
		if e.ID == "" || e.URL == "" || time.Since(e.Written) >= 20*time.Hour {
			delete(c, k)
		}
	}
	return c, path, nil
}

func cacheDir() (string, error) {
	if runtime.GOOS == "windows" {
		return os.UserCacheDir()
	}
	if dir := os.Getenv("XDG_CACHE_HOME"); filepath.IsAbs(dir) {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".cache"), err
}

// Serialize only the local read-modify-write, never the network requests.
var cacheWrites sync.Mutex

func updateCache(key string, value entry, remove bool) error {
	cacheWrites.Lock()
	defer cacheWrites.Unlock()
	c, path, err := readCache()
	if err != nil {
		return err
	}
	if remove {
		if c[key].ID != value.ID {
			return nil
		}
		delete(c, key)
	} else {
		c[key] = value
	}
	failure := errors.New("Cannot save private upload cache")
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0700) != nil {
		return failure
	}
	f, err := os.CreateTemp(dir, ".codex-video-uploads-*")
	if err != nil {
		return failure
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c)
	if closeErr := f.Close(); err != nil || closeErr != nil || os.Rename(f.Name(), path) != nil {
		return failure
	}
	return nil
}

// Match the original gateway and credential as well as the file identity.
func (g *gateway) localReference(id string) (string, os.FileInfo, error) {
	c, _, err := readCache()
	if err != nil {
		return "", nil, err
	}
	for key, e := range c {
		if e.ID != id || e.Path == "" {
			continue
		}
		info, err := localVideo(e.Path)
		if err == nil && info.Size() == e.Size && info.ModTime().UnixNano() == e.MtimeNS && g.cacheKey(info, e.Path) == key {
			return e.Path, info, nil
		}
	}
	return "", nil, unavailable
}

type recovery struct {
	done  chan struct{}
	value entry
	err   error
}

// Join before looking up the old ID. Its disk record can disappear while
// the leader is still publishing the new reference.
func (g *gateway) recoverUpload(id string, refresh func() (entry, error)) (entry, error) {
	r := &recovery{done: make(chan struct{})}
	if pending, loaded := g.recoveries.LoadOrStore(id, r); loaded {
		leader := pending.(*recovery)
		<-leader.done
		return leader.value, leader.err
	}
	defer g.recoveries.Delete(id)
	defer close(r.done)
	if replacement, ok := g.replacements.Load(id); ok {
		r.value = replacement.(entry)
	} else {
		r.value, r.err = refresh()
		if r.err == nil && r.value.ID != id {
			g.replacements.Store(id, r.value)
		}
	}
	return r.value, r.err
}

func (g *gateway) cachedUpload(path string, info os.FileInfo, stale string, updates *progress) (entry, error) {
	key := g.cacheKey(info, path)
	// Wait for an identical in-flight upload, then check the disk again.
	done := make(chan struct{})
	for {
		pending, loaded := g.uploads.LoadOrStore(key, done)
		if !loaded {
			break
		}
		<-pending.(chan struct{})
	}
	defer close(done)
	defer g.uploads.Delete(key)
	f, err := openVideo(path, info)
	if err != nil {
		return entry{}, err
	}
	defer f.Close()
	c, _, err := readCache()
	if err != nil {
		return entry{}, err
	}
	if e, ok := c[key]; ok && e.ID != stale {
		// Older records have the same cache key but no reverse lookup fields.
		if e.Path == "" {
			e.Path, e.Size, e.MtimeNS = path, info.Size(), info.ModTime().UnixNano()
			if err := updateCache(key, e, false); err != nil {
				return entry{}, err
			}
		}
		if !urlExpiring(e.URL, time.Now()) {
			return e, nil
		}
		// The file outlives its signed URL (about five minutes); ask for a new one.
		if fresh, err := g.confirm(e.ID); err == nil {
			e.URL = fresh.URL
			return e, updateCache(key, e, false)
		}
	}
	e, err := g.upload(f, info, updates)
	if err != nil {
		return entry{}, err
	}
	return e, updateCache(key, e, false)
}
