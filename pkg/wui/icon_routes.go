package wui

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/liuy/gbot/pkg/config"
)

// One mirrored icon is small by construction (the catalog's SVGs are a few
// KB), so the cap only stops a misbehaving upstream from filling the disk
// or a response buffer.
const iconMaxBytes = 256 << 10

// iconMaxAge is how long a cached icon counts as fresh. Past it the old
// bytes still go out at once and a refresh runs behind, so reopening a card
// never waits on the CDN for an icon already on disk.
const iconMaxAge = 7 * 24 * time.Hour

// iconCSP makes a top-level open of the icon URL inert. The route mirrors
// any http(s) image onto an origin with no authentication, and an SVG is a
// document: without the sandbox its scripts would run as that origin. An
// <img> embedding never applies the response's CSP, so icons render as
// before; the inline styles stay for SVGs that colour themselves.
const iconCSP = "default-src 'none'; style-src 'unsafe-inline'; sandbox"

// iconClient is shared so keep-alive connections pool across requests; the
// timeout bounds a hung CDN on the cold miss, the only path a client waits.
var iconClient = &http.Client{Timeout: 10 * time.Second}

// iconRefresh is one background refresh of a stale icon. iconRefreshes keys
// the flights by cache hash: x/sync/singleflight is not a dependency of this
// module, so the coalescing is a LoadOrStore. done closes once the flight
// is deregistered, for whoever must observe the refreshed file rather than
// poll for it; the request path itself never waits on it.
type iconRefresh struct {
	done chan struct{}
}

var iconRefreshes sync.Map // hash -> *iconRefresh

// serveIcon mirrors one http(s) icon same-origin through a disk cache:
//
//	GET /plugins/icon?src=<http(s) URL>
//
// Deliberately generic: no plugin, host or allowlist, since the wui has no
// authentication and a list would only guard the door behind the open one.
// What stays is what makes the cache trustworthy: an http(s) src, an image/*
// upstream type and a size cap, all checked before a byte is cached.
func serveIcon(w http.ResponseWriter, r *http.Request) {
	src := r.URL.Query().Get("src")
	u, err := url.Parse(src)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		http.Error(w, "src must be an http(s) URL", http.StatusBadRequest)
		return
	}
	hash := iconHash([]byte(src))
	dir, err := iconCacheDir()
	if err != nil {
		http.Error(w, "cache dir unavailable", http.StatusInternalServerError)
		return
	}
	dataPath, ctPath := filepath.Join(dir, hash), filepath.Join(dir, hash+".ct")
	data, ct, modTime, cacheErr := readIconCache(dataPath, ctPath)
	if cacheErr != nil {
		// Nothing usable on disk: this one request pays the upstream, later
		// ones read the pair it leaves behind.
		data, ct, err = fetchIcon(src)
		if err != nil {
			slog.Warn("wui: icon fetch", "src", src, "error", err)
			http.Error(w, "icon upstream failed", http.StatusBadGateway)
			return
		}
		if err := storeIcon(dataPath, ctPath, data, ct); err != nil {
			slog.Warn("wui: icon cache write", "src", src, "error", err)
		}
	} else if time.Since(modTime) > iconMaxAge {
		startIconRefresh(src, hash, dataPath, ctPath)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400, stale-while-revalidate=604800")
	w.Header().Set("Content-Security-Policy", iconCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Keyed to the bytes served, not the URL: a refresh lands new bytes
	// under the same file, and a client holding the old tag must get them
	// rather than a 304 for the copy it already has.
	etag := `"` + iconHash(data) + `"`
	w.Header().Set("ETag", etag)
	if iconMatchesETag(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if _, err := w.Write(data); err != nil {
		slog.Warn("wui: icon write", "src", src, "error", err)
	}
}

// iconCacheDir resolves ~/.gbot/cache/icons under the live HOME, the root
// every other gbot cache shares.
func iconCacheDir() (string, error) {
	dir, err := config.ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "cache", "icons"), nil
}

// iconHash is sha256 in hex: the cache key for a src, the ETag body for the
// bytes served.
func iconHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// readIconCache returns the cached bytes, their content type and the data
// file's mtime; any missing piece counts as a miss. Age and bytes come from
// one open file so a refresh renaming over it mid-read cannot pair old
// bytes with a new date.
func readIconCache(dataPath, ctPath string) ([]byte, string, time.Time, error) {
	f, err := os.Open(dataPath)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, "", time.Time{}, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	ct, err := os.ReadFile(ctPath)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	return data, string(ct), st.ModTime(), nil
}

// fetchIcon pulls src once and holds the upstream to the two contracts a
// cached icon must meet: an image/* type and at most iconMaxBytes.
func fetchIcon(src string) ([]byte, string, error) {
	resp, err := iconClient.Get(src)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	declared := resp.Header.Get("Content-Type")
	mt, _, err := mime.ParseMediaType(declared)
	if err != nil || !strings.HasPrefix(mt, "image/") {
		return nil, "", fmt.Errorf("upstream content type %q is not an image", declared)
	}
	// One byte past the cap tells "too big" apart from "exactly the cap".
	data, err := io.ReadAll(io.LimitReader(resp.Body, iconMaxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > iconMaxBytes {
		return nil, "", fmt.Errorf("upstream body exceeds %d bytes", iconMaxBytes)
	}
	return data, mt, nil
}

// storeIcon lands the pair atomically, content type first: the data file is
// the hit marker, so a reader that finds it always finds its .ct beside it.
func storeIcon(dataPath, ctPath string, data []byte, ct string) error {
	if err := os.MkdirAll(filepath.Dir(dataPath), 0o755); err != nil {
		return err
	}
	if err := writeFileAtomic(ctPath, []byte(ct)); err != nil {
		return err
	}
	return writeFileAtomic(dataPath, data)
}

// writeFileAtomic renames a finished temp file over path, so a concurrent
// reader never sees a half-written icon and a crash leaves no truncated one.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	// Best-effort discard on the failure paths: the original error is the
	// report, a second one while removing the temp file adds nothing.
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// startIconRefresh kicks one background refresh per hash; a stale hit that
// finds a flight already running just serves the old bytes.
func startIconRefresh(src, hash, dataPath, ctPath string) {
	call := &iconRefresh{done: make(chan struct{})}
	if _, busy := iconRefreshes.LoadOrStore(hash, call); busy {
		return
	}
	go func() {
		// Deregister before closing done, so whoever joins the flight finds
		// the map already clean and a later stale hit free to start a new one.
		defer close(call.done)
		defer iconRefreshes.Delete(hash)
		data, ct, err := fetchIcon(src)
		if err != nil {
			slog.Warn("wui: icon refresh", "src", src, "error", err)
			return
		}
		if err := storeIcon(dataPath, ctPath, data, ct); err != nil {
			slog.Warn("wui: icon cache write", "src", src, "error", err)
		}
	}()
}

// iconMatchesETag reports whether an If-None-Match value covers etag: a
// comma-separated list of tags, or the wildcard. The comparison is weak
// (RFC 9110 §13.1.2): a W/ prefix on the client's tag is not a difference.
func iconMatchesETag(header, etag string) bool {
	for _, tag := range strings.Split(header, ",") {
		if tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/"); tag == "*" || tag == etag {
			return true
		}
	}
	return false
}
