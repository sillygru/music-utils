package httpserver

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// gzipMinSize is the body size below which compressing is not worth it: the
// response already fits in one packet.
const gzipMinSize = 1 << 10

var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// gzipMiddleware compresses responses for clients that accept it. Every
// response of this API is text, so size is the only thing to decide on.
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if r.Method == http.MethodHead || !acceptsGzip(r.Header.Values("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		zipped := &gzipResponseWriter{ResponseWriter: w}
		next.ServeHTTP(zipped, r)
		// Not deferred: after a panic, whatever was held back is dropped so the
		// recovery middleware can still answer with a clean error.
		zipped.finish()
	})
}

// acceptsGzip reports whether gzip is listed without being refused by q=0.
func acceptsGzip(values []string) bool {
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			coding, params, _ := strings.Cut(item, ";")
			if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
				continue
			}
			weight, found := strings.CutPrefix(strings.ToLower(strings.ReplaceAll(params, " ", "")), "q=")
			if !found {
				return true
			}
			q, err := strconv.ParseFloat(weight, 64)
			return err == nil && q > 0
		}
	}
	return false
}

// gzipResponseWriter holds the response back until it is known to be large
// enough to compress.
type gzipResponseWriter struct {
	http.ResponseWriter
	status int
	held   bytes.Buffer
	zip    *gzip.Writer
}

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *gzipResponseWriter) Write(body []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.zip != nil {
		return w.zip.Write(body)
	}
	w.held.Write(body)
	if w.held.Len() < gzipMinSize {
		return len(body), nil
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Del("Content-Length")
	w.ResponseWriter.WriteHeader(w.status)
	w.zip = gzipWriters.Get().(*gzip.Writer)
	w.zip.Reset(w.ResponseWriter)
	if _, err := w.zip.Write(w.held.Bytes()); err != nil {
		return 0, err
	}
	return len(body), nil
}

func (w *gzipResponseWriter) finish() {
	if w.zip != nil {
		_ = w.zip.Close()
		gzipWriters.Put(w.zip)
		return
	}
	if w.status != 0 {
		w.ResponseWriter.WriteHeader(w.status)
		_, _ = w.ResponseWriter.Write(w.held.Bytes())
	}
}
