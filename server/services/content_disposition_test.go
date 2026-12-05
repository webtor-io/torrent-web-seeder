package services

import (
	"mime"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The file name is the torrent author's. Whatever it holds, the header reads
// back as one attachment with one filename equal to the name's last element,
// and the header itself is printable ASCII.
func TestServeHeadersContentDisposition(t *testing.T) {
	for _, c := range []struct{ name, exact string }{
		{"movie.mp4", `attachment; filename=movie.mp4`},
		{`film.mp4"; filename="film.exe`, `attachment; filename="film.mp4\"; filename=\"film.exe"`},
		{"Фильм 2.mkv", `attachment; filename*=utf-8''%D0%A4%D0%B8%D0%BB%D1%8C%D0%BC%202.mkv`},
		{`a\b.mkv`, `attachment; filename="a\\b.mkv"`},
		{"a\r\nX-Injected: 1.mkv", `attachment; filename*=utf-8''a%0D%0AX-Injected%3A%201.mkv`},
	} {
		rec := httptest.NewRecorder()
		if !serveHeaders(rec, httptest.NewRequest(http.MethodGet, "/h/Dir/x?download=true", nil), "Dir/"+c.name) {
			t.Fatalf("%q: ?download not seen", c.name)
		}
		h := rec.Header().Get("Content-Disposition")
		if h != c.exact {
			t.Errorf("%q: Content-Disposition %q, want %q", c.name, h, c.exact)
		}
		for i := 0; i < len(h); i++ {
			if h[i] < ' ' || h[i] > '~' {
				t.Errorf("%q: byte %#x at %d in %q", c.name, h[i], i, h)
				break
			}
		}
		typ, params, err := mime.ParseMediaType(h)
		if err != nil || typ != "attachment" || len(params) != 1 || params["filename"] != c.name {
			t.Errorf("%q: Content-Disposition %q reads as %q %q %v", c.name, h, typ, params, err)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/octet-stream" {
			t.Errorf("%q: Content-Type %q", c.name, ct)
		}
	}
}
