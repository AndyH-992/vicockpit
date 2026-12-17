package main

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func gzipServe(t *testing.T, handler http.HandlerFunc, method, acceptEncoding string, extra map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/x", nil)
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	gzipMiddleware(handler).ServeHTTP(rec, req)
	return rec
}

func TestGzipCompressesJSON(t *testing.T) {
	body := `{"data":[` + strings.Repeat(`{"outside_temp":3.5,"supply_temp":35.1},`, 500) + `{}]}`
	rec := gzipServe(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "99999")
		io.WriteString(w, body)
	}, http.MethodGet, "br, gzip;q=0.8", nil)
	if rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("Content-Length") != "" {
		t.Fatalf("headers %v", rec.Header())
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary missing: %v", rec.Header())
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if string(plain) != body {
		t.Fatalf("body changed")
	}
	if rec.Body.Len() >= len(body)/5 {
		t.Fatalf("hardly compressed: %d of %d", rec.Body.Len(), len(body))
	}
}

func TestGzipSniffsHTMLWithoutContentType(t *testing.T) {
	rec := gzipServe(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "<!DOCTYPE html><html><body>"+strings.Repeat("Hallo ", 200)+"</body></html>")
	}, http.MethodGet, "gzip", nil)
	if rec.Header().Get("Content-Encoding") != "gzip" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("headers %v", rec.Header())
	}
}

// Unchanged: client without gzip, refused gzip, HEAD, ranges, images, 304 and streams
func TestGzipPassesThrough(t *testing.T) {
	jsonHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"a":1}`)
	}
	cases := []struct {
		name    string
		handler http.HandlerFunc
		method  string
		accept  string
		extra   map[string]string
	}{
		{"no gzip", jsonHandler, http.MethodGet, "", nil},
		{"gzip refused", jsonHandler, http.MethodGet, "gzip;q=0, deflate", nil},
		{"HEAD", jsonHandler, http.MethodHead, "gzip", nil},
		{"range", jsonHandler, http.MethodGet, "gzip", map[string]string{"Range": "bytes=0-3"}},
		{"png", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte{0x89, 'P', 'N', 'G'})
		}, http.MethodGet, "gzip", nil},
		{"not modified", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/css")
			w.WriteHeader(http.StatusNotModified)
		}, http.MethodGet, "gzip", nil},
	}
	for _, c := range cases {
		rec := gzipServe(t, c.handler, c.method, c.accept, c.extra)
		if rec.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s: compressed", c.name)
		}
	}
}

func TestGzipKeepsStreams(t *testing.T) {
	rec := gzipServe(t, func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("no http.Flusher")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: eins\n\n")
		flusher.Flush()
		io.WriteString(w, "data: zwei\n\n")
		flusher.Flush()
	}, http.MethodGet, "gzip", nil)
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != "data: eins\n\ndata: zwei\n\n" || !rec.Flushed {
		t.Fatalf("stream changed: %v %q flushed=%v", rec.Header(), rec.Body.String(), rec.Flushed)
	}
}

func TestAcceptsGzip(t *testing.T) {
	for header, want := range map[string]bool{
		"gzip": true, "gzip, deflate, br": true, "br;q=1.0, gzip;q=0.5": true, "GZIP": true,
		"": false, "br": false, "gzip;q=0": false, "gzip; q=0.0": false, "x-gzip": false,
	} {
		if got := acceptsGzip(header); got != want {
			t.Errorf("%q: %v", header, got)
		}
	}
}
