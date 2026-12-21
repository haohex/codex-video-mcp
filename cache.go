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
	path := filepath.Join(dir, "newapi-video-mcp", "uploads.json")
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
	f, err := os.CreateTemp(dir, ".uploads-*")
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

func (g *gateway) cachedUpload(key, path string, info os.FileInfo) (entry, error) {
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
	c, _, err := readCache()
	if err != nil {
		return entry{}, err
	}
	if e, ok := c[key]; ok {
		return e, nil
	}
	e, err := g.upload(path, info)
	if err != nil {
		return entry{}, err
	}
	return e, updateCache(key, e, false)
}
