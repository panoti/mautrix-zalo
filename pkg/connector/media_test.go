package connector

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/event"
)

func TestAddresses(t *testing.T) {
	for _, address := range []string{"127.0.0.1:443", "10.0.0.5:443", "192.168.1.1:443", "172.18.0.2:443", "169.254.169.254:443",
		"100.64.1.1:443", "[::1]:443", "[fd00::1]:443", "[::ffff:10.0.0.5]:443", "0.0.0.0:443", "224.0.0.1:443"} {
		if onlyPublic("tcp", address, nil) == nil {
			t.Errorf("%s was allowed", address)
		}
	}
	for _, address := range []string{"1.1.1.1:443", "[2606:4700:4700::1111]:443"} {
		if err := onlyPublic("tcp", address, nil); err != nil {
			t.Error(err)
		}
	}
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	if _, err := open(context.Background(), server.URL, 100); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("an address without https: %v", err)
	}
	for from, want := range map[string]string{
		"https://photo.example/no/jxl/9991/abc.jxl": "https://photo.example/no/jpg/9991/abc.jpg",
		"https://photo.example/jxl/abc.jxl?a=jxl":   "https://photo.example/jpg/abc.jpg?a=jxl",
		"https://photo.example/abc.jpg":             "https://photo.example/abc.jpg",
		"":                                          "",
	} {
		if got := asJPEG(from); got != want {
			t.Errorf("%q becomes %q", from, got)
		}
	}
}

func TestDownload(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/long":
			w.(http.Flusher).Flush() // no length
			_, _ = w.Write(make([]byte, 5000))
		case "/none":
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	original := HTTP
	HTTP = server.Client()
	defer func() { HTTP = original }()
	if data, _, err := fetch(context.Background(), server.URL+"/long", 5000); err != nil || len(data) != 5000 {
		t.Errorf("%d bytes: %v", len(data), err)
	}
	if _, _, err := fetch(context.Background(), server.URL+"/long", 4999); !errors.Is(err, errTooBig) {
		t.Errorf("a file over the limit: %v", err)
	}
	for _, path := range []string{"/none", "/missing"} {
		if _, _, err := fetch(context.Background(), server.URL+path, 100); err == nil {
			t.Errorf("no error for %s", path)
		}
	}
}

func TestTypes(t *testing.T) {
	for data, want := range map[string]string{
		"\xff\xd8\xff\xe0": "image/jpeg", "GIF89a": "image/gif", "\x00\x00\x00\x1cftypisom": "video/mp4", "\x00\x00\x00\x1cftypqt  ": "video/quicktime",
		"\x00\x00\x00\x1cftypheic": "image/heic", "\xff\x0a\xfa\x4f\xe8\x93": "image/jxl", "<html><body>": "text/html",
	} {
		if got := sniff([]byte(data)); got != want {
			t.Errorf("%q is %s, want %s", data, got, want)
		}
	}
	for name, want := range map[string]string{"a.xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "a.zip": "application/zip", "a": "application/zip"} {
		if got := typeOf(name, "application/zip"); got != want {
			t.Errorf("%s is %s, want %s", name, got, want)
		}
	}
	for from, want := range map[string]string{"IMG_1.HEIC": "IMG_1.jpg", "a.JPEG": "a.JPEG", "": "file.jpg", "ảnh": "ảnh.jpg"} {
		if got := withEnding(from, ".jpg", ".jpeg"); got != want {
			t.Errorf("%q becomes %q, want %q", from, got, want)
		}
	}
}

func TestGrid(t *testing.T) {
	for _, c := range [][5]int{{260, 130, 2, 2, 1}, {520, 390, 12, 4, 3}, {130, 1300, 10, 1, 10}, {260, 130, 3, 0, 0}, {0, 0, 2, 0, 0}, {100, 100, 0, 0, 0}} {
		if columns, rows := grid(c[0], c[1], c[2]); columns != c[3] || rows != c[4] {
			t.Errorf("%v: %d x %d", c, columns, rows)
		}
	}
	if got := waveform([]float64{0, 500, 1000}); !slices.Equal(got, []int{0, 512, 1024}) {
		t.Errorf("waveform: %v", got)
	}
}

func TestPlace(t *testing.T) {
	for _, a := range []model.AttachmentContent{
		{Params: `{"latitude":10.5,"longitude":"106.25"}`}, {Description: `{"lat":"10.5","lng":106.25}`, Params: "none"},
	} {
		content := place(a)
		if content == nil || content.GeoURI != "geo:10.5,106.25" || content.MsgType != event.MsgLocation {
			t.Errorf("%+v: %+v", a, content)
		}
	}
	if content := place(model.AttachmentContent{Title: "đâu đó", Params: `{"latitude":"here","longitude":1}`}); content != nil {
		t.Errorf("a place from nothing: %+v", content)
	}
	if got := placeText(&event.MessageEventContent{Body: "Nhà", GeoURI: "geo:10.5,106.25;u=35"}); got != "📍 Nhà\nhttps://maps.google.com/?q=10.5,106.25" {
		t.Errorf("%q", got)
	}
}

func TestEchoes(t *testing.T) {
	var e echoes
	if e.seen("a") {
		t.Error("nothing was expected")
	}
	e.expect("a")
	e.expect("a")
	for i, want := range []bool{true, true, false} {
		if e.seen("a") != want {
			t.Errorf("time %d: want %v", i, want)
		}
	}
	e.expect("b")
	e.expected["b"][0] = e.expected["b"][0].Add(-2 * echoTimeout)
	if e.seen("b") {
		t.Error("this one is too old")
	}
}
