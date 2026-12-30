package connector

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"syscall"
	"time"
)

// HTTP gets pictures and files from Zalo's servers. The addresses are part of messages, so a stranger could name any
// server: only https and public addresses are allowed. Tests replace it.
var HTTP = &http.Client{
	Timeout: 15 * time.Minute, // for a whole file
	Transport: onlyHTTPS{&http.Transport{
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, Control: onlyPublic}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       time.Minute,
		ForceAttemptHTTP2:     true,
	}},
}

type onlyHTTPS struct{ http.RoundTripper }

func (t onlyHTTPS) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" {
		return nil, errors.New("not an https address")
	}
	return t.RoundTripper.RoundTrip(request)
}

// sharedNetwork is for providers that put many customers behind one address, and also used inside of some networks.
var sharedNetwork = netip.MustParsePrefix("100.64.0.0/10")

func onlyPublic(_, address string, _ syscall.RawConn) error {
	target, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := target.Addr().Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || sharedNetwork.Contains(ip) {
		return fmt.Errorf("%s is not a public address", ip)
	}
	return nil
}

var errTooBig = errors.New("the file is too big")

// download is a file that is about to be read.
type download struct {
	io.Reader
	body io.Closer
	size int64 // 0 if the server doesn't say
	mime string
}

func (d *download) Close() error { return d.body.Close() }

// open starts to download a file and looks at its first bytes to find out what it is.
func open(ctx context.Context, address string, limit int64) (*download, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	answer, err := HTTP.Do(request)
	if err != nil {
		return nil, err
	}
	if answer.StatusCode != http.StatusOK {
		answer.Body.Close()
		return nil, fmt.Errorf("HTTP status %d for a file", answer.StatusCode)
	}
	if answer.ContentLength > limit {
		answer.Body.Close()
		return nil, errTooBig
	}
	content := bufio.NewReader(&limited{answer.Body, limit})
	start, err := content.Peek(512)
	if len(start) == 0 {
		answer.Body.Close()
		if err == io.EOF {
			err = errors.New("the file is empty")
		}
		return nil, err
	}
	return &download{Reader: content, body: answer.Body, size: max(answer.ContentLength, 0), mime: sniff(start)}, nil
}

func fetch(ctx context.Context, address string, limit int64) ([]byte, string, error) {
	file, err := open(ctx, address, limit)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	return data, file.mime, err
}

// limited is a reader that fails after so many bytes, instead of ending there.
type limited struct {
	io.Reader
	left int64
}

func (l *limited) Read(p []byte) (int, error) {
	n, err := l.Reader.Read(p)
	if l.left -= int64(n); l.left < 0 {
		return 0, errTooBig
	}
	return n, err
}

// sniff says what a file is by its first bytes.
func sniff(data []byte) string {
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		switch brand := string(data[8:12]); brand {
		case "qt  ":
			return "video/quicktime"
		case "M4A ", "M4B ":
			return "audio/mp4"
		case "heic", "heix", "mif1", "msf1", "heim", "heis":
			return "image/heic"
		case "avif", "avis":
			return "image/avif"
		}
		return "video/mp4"
	}
	if strings.HasPrefix(string(data), "\xff\x0a") || strings.HasPrefix(string(data), "\x00\x00\x00\x0cJXL ") {
		return "image/jxl"
	}
	kind, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	return kind
}

// endings that alpine and Go don't know.
var endings = map[string]string{
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".doc":  "application/msword", ".xls": "application/vnd.ms-excel", ".ppt": "application/vnd.ms-powerpoint",
	".csv": "text/csv", ".md": "text/markdown", ".apk": "application/vnd.android.package-archive",
}

// typeOf says what a file is, by its name if the first bytes only say how it is packed.
func typeOf(name, sniffed string) string {
	switch sniffed {
	case "application/octet-stream", "application/zip", "text/plain", "text/xml":
		ending := strings.ToLower(path.Ext(name))
		if known := endings[ending]; known != "" {
			return known
		}
		if known, _, _ := mime.ParseMediaType(mime.TypeByExtension(ending)); known != "" {
			return known
		}
	}
	return sniffed
}

// asJPEG is the address of the same photo as a JPEG. Newer apps send JPEG XL, which few Matrix clients can show, and
// Zalo has both.
func asJPEG(address string) string {
	parsed, err := url.Parse(address)
	if err != nil || !strings.HasSuffix(parsed.Path, ".jxl") {
		return address
	}
	parsed.Path = strings.Replace(strings.TrimSuffix(parsed.Path, ".jxl")+".jpg", "/jxl/", "/jpg/", 1)
	return parsed.String()
}
