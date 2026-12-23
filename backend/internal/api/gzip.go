package api

import (
	"bytes"
	"compress/gzip"
	"io/fs"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// gzipMinSize skips files that fit in about one packet anyway.
const gzipMinSize = 1024

// gzipAssets compresses the text files under assets/ once, at startup, and
// returns them by path. Doing it up front means no CPU is spent per request, so
// asset downloads cannot be used to load the server. Fonts and images are
// already compressed. API responses are deliberately left alone: compressing
// secrets next to attacker-influenced input leaks them by size (BREACH).
func gzipAssets(dist fs.FS) map[string][]byte {
	out := map[string][]byte{}
	err := fs.WalkDir(dist, "assets", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch path.Ext(name) {
		case ".js", ".css", ".svg", ".json":
		default:
			return nil
		}
		raw, err := fs.ReadFile(dist, name)
		if err != nil || len(raw) < gzipMinSize {
			return err
		}
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression) // the level is valid
		_, _ = zw.Write(raw)                                     // a bytes.Buffer never fails
		_ = zw.Close()
		if buf.Len() < len(raw) {
			out[name] = buf.Bytes()
		}
		return nil
	})
	if err != nil {
		// Not fatal: anything missing from the map is served uncompressed.
		log.Printf("static: some assets not precompressed: %v", err)
	}
	return out
}

// acceptsGzip reports whether the client lists gzip in Accept-Encoding without
// refusing it (q=0).
func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		coding, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
			continue
		}
		q, found := strings.CutPrefix(strings.ReplaceAll(strings.ToLower(params), " ", ""), "q=")
		if !found {
			return true
		}
		weight, err := strconv.ParseFloat(q, 64)
		return err == nil && weight > 0
	}
	return false
}
