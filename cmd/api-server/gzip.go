package main

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
	skip        bool
}

func (g *gzipResponseWriter) shouldSkipStatus(code int) bool {
	if code == http.StatusNoContent || code == http.StatusNotModified || (code >= 100 && code < 200) {
		return true
	}
	ct := g.Header().Get("Content-Type")
	if strings.HasPrefix(ct, "text/event-stream") {
		return true
	}
	if g.Header().Get("Content-Encoding") != "" {
		return true
	}
	return false
}

func (g *gzipResponseWriter) initGzipIfNeeded() {
	if g.skip || g.gz != nil {
		return
	}
	if strings.HasPrefix(g.Header().Get("Content-Type"), "text/event-stream") || g.Header().Get("Content-Encoding") != "" {
		g.skip = true
		return
	}
	g.Header().Del("Content-Length")
	g.Header().Set("Content-Encoding", "gzip")
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(g.ResponseWriter)
	g.gz = gz
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	if g.shouldSkipStatus(code) {
		g.skip = true
		g.ResponseWriter.WriteHeader(code)
		return
	}
	g.initGzipIfNeeded()
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		if g.Header().Get("Content-Type") == "" {
			g.Header().Set("Content-Type", http.DetectContentType(p))
		}
		g.WriteHeader(http.StatusOK)
	}
	if g.skip || g.gz == nil {
		return g.ResponseWriter.Write(p)
	}
	return g.gz.Write(p)
}

func (g *gzipResponseWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if flusher, ok := g.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

func (g *gzipResponseWriter) finish() {
	if g.gz != nil {
		_ = g.gz.Close()
		g.gz.Reset(io.Discard)
		gzipWriterPool.Put(g.gz)
		g.gz = nil
	}
}

// gzipMiddleware compresses eligible HTTP responses when the client sends
// Accept-Encoding: gzip, while bypassing SSE streams, HEAD requests, and
// bodyless status codes (204/304).
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodHead ||
			r.URL.Path == "/api/workspaces/events" ||
			strings.Contains(r.Header.Get("Accept"), "text/event-stream") ||
			!strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		grw := &gzipResponseWriter{ResponseWriter: w}
		defer grw.finish()
		next.ServeHTTP(grw, r)
	})
}
