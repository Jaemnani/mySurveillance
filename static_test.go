package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func TestServeStatic(t *testing.T) {
	page := bytes.Repeat([]byte("<p>hello</p>\n"), 200)
	files, err := loadStatic(fstest.MapFS{"index.html": {Data: page}, "icon.png": {Data: []byte("\x89PNG\r\n\x1a\nxx")}})
	if err != nil {
		t.Fatal(err)
	}
	h := serveStatic(files)
	get := func(path string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}

	w := get("/", map[string]string{"Accept-Encoding": "br, gzip"})
	if w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" || w.Body.Len() >= len(page) {
		t.Fatalf("gzip: %d %v %d bytes", w.Code, w.Header(), w.Body.Len())
	}
	zr, _ := gzip.NewReader(w.Body)
	if got, _ := io.ReadAll(zr); !bytes.Equal(got, page) {
		t.Error("gzip body differs")
	}
	etag := w.Header().Get("ETag")

	if w := get("/index.html", nil); w.Header().Get("Content-Encoding") != "" || !bytes.Equal(w.Body.Bytes(), page) {
		t.Errorf("plain: %v", w.Header())
	}
	if w := get("/", map[string]string{"Accept-Encoding": "gzip;q=0"}); w.Header().Get("Content-Encoding") != "" {
		t.Error("gzip sent though refused")
	}
	if w := get("/", map[string]string{"If-None-Match": etag}); w.Code != 304 || w.Body.Len() != 0 {
		t.Errorf("revalidation: %d", w.Code)
	}
	if w := get("/icon.png", map[string]string{"Accept-Encoding": "gzip"}); w.Header().Get("Content-Encoding") != "" || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("png: %v", w.Header())
	}
	if w := get("/nope.js", nil); w.Code != 404 {
		t.Errorf("missing file: %d", w.Code)
	}
}
