// Ohmwork server: static hosting + per-user learning-progress sync.
//
// The site itself is a fully static Vite build (see STATIC_DIR). This binary
// exists to persist the learner's progress on the box instead of only in the
// browser's localStorage, keyed by the Lazycat platform identity header
// X-HC-User-ID injected by lzc-ingress. Progress files live under DATA_DIR as
// one small JSON document per user; the directory is a bind-mounted volume so
// data survives container restarts and upgrades.
package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	maxBodyBytes  = 1 << 20 // 1 MiB is far beyond any realistic progress map
	maxUIDLength  = 128
	maxKeyLength  = 256
	maxEntryCount = 100000
)

var (
	staticDir = envOr("STATIC_DIR", "/srv/dist")
	dataDir   = envOr("DATA_DIR", "/data")
	listenAddr = ":" + envOr("PORT", "80")

	// fileLocks serializes read-modify-write per progress file.
	fileLocks sync.Map // string -> *sync.Mutex
)

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Fatalf("data dir: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/api/progress", handleProgress)
	mux.Handle("/", staticHandler())

	log.Printf("ohmwork-server listening on %s (static=%s data=%s)", listenAddr, staticDir, dataDir)
	log.Fatal(http.ListenAndServe(listenAddr, mux))
}

// --- progress API -----------------------------------------------------------

// uidFromRequest extracts the platform identity. lzc-ingress strips any
// client-supplied X-HC-* headers and injects its own after authentication, so
// on the trusted ingress path a present header is authoritative.
func uidFromRequest(r *http.Request) (string, error) {
	uid := strings.TrimSpace(r.Header.Get("X-HC-User-ID"))
	if uid == "" {
		return "", errors.New("missing X-HC-User-ID")
	}
	return sanitizeUID(uid), nil
}

// sanitizeUID makes the uid safe as a file name: printable alphanumerics and
// a few separators are kept, everything else is hex-encoded.
func sanitizeUID(uid string) string {
	var b strings.Builder
	for _, c := range uid {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' {
			b.WriteRune(c)
		} else {
			b.WriteString("_x" + hex.EncodeToString([]byte(string(c))))
		}
		if b.Len() > maxUIDLength*4 {
			break
		}
	}
	return b.String()
}

func progressPath(uid string) string {
	return filepath.Join(dataDir, uid+".json")
}

func lockFor(path string) *sync.Mutex {
	l, _ := fileLocks.LoadOrStore(path, &sync.Mutex{})
	return l.(*sync.Mutex)
}

// readProgress loads the stored map; a missing file is an empty map.
func readProgress(path string) (map[string]float64, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]float64{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]float64{}
	if err := json.Unmarshal(raw, &m); err != nil {
		// A corrupt file should not lock the user out; start fresh.
		return map[string]float64{}, nil
	}
	return m, nil
}

// writeProgress atomically replaces the progress file (tmp + rename).
func writeProgress(path string, m map[string]float64) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// validProgress enforces the shape {lessonKey: unixMillis}.
func validProgress(m map[string]float64) error {
	if len(m) > maxEntryCount {
		return fmt.Errorf("too many entries: %d", len(m))
	}
	for k, v := range m {
		if k == "" || len(k) > maxKeyLength {
			return fmt.Errorf("invalid key length: %d", len(k))
		}
		if v < 0 || v > 1e15 { // sane unix-millis range
			return fmt.Errorf("invalid timestamp for %q", k)
		}
	}
	return nil
}

// mergeProgress keeps the newer timestamp per key.
func mergeProgress(base, incoming map[string]float64) map[string]float64 {
	for k, v := range incoming {
		if v > base[k] {
			base[k] = v
		}
	}
	return base
}

func handleProgress(w http.ResponseWriter, r *http.Request) {
	uid, err := uidFromRequest(r)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	path := progressPath(uid)
	mu := lockFor(path)

	switch r.Method {
	case http.MethodGet:
		mu.Lock()
		m, err := readProgress(path)
		mu.Unlock()
		if err != nil {
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		writeJSON(w, m)

	case http.MethodPut:
		incoming := map[string]float64{}
		dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes))
		if err := dec.Decode(&incoming); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if err := validProgress(incoming); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		stored, err := readProgress(path)
		if err == nil {
			stored = mergeProgress(stored, incoming)
			err = writeProgress(path, stored)
		}
		mu.Unlock()
		if err != nil {
			http.Error(w, "write failed", http.StatusInternalServerError)
			return
		}
		writeJSON(w, stored)

	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// --- static hosting ---------------------------------------------------------

// staticHandler mirrors the GitHub Pages behaviour the site was built for:
// extensionless URLs resolve to <path>.html or <path>/index.html, and unknown
// paths fall back to 404.html (the SPA shell) with a 404 status.
func staticHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := filepath.Clean("/" + r.URL.Path) // also strips traversal
		candidates := []string{
			filepath.Join(staticDir, p),
			filepath.Join(staticDir, p+".html"),
			filepath.Join(staticDir, p, "index.html"),
		}
		for _, c := range candidates {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				setCacheHeaders(w, c)
				http.ServeFile(w, r, c)
				return
			}
		}
		// Unknown path: the pre-rendered 404.html shell, with a real 404
		// status so it stays out of search indexes, as upstream intends.
		raw, err := os.ReadFile(filepath.Join(staticDir, "404.html"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusNotFound)
		if r.Method == http.MethodGet {
			_, _ = w.Write(raw)
		}
	})
}

// setCacheHeaders: Vite emits content-hashed assets that can be cached
// forever; everything else (html, sitemap) is revalidated so upgrades
// propagate immediately.
func setCacheHeaders(w http.ResponseWriter, path string) {
	if strings.HasPrefix(path, filepath.Join(staticDir, "assets")+string(os.PathSeparator)) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
}
