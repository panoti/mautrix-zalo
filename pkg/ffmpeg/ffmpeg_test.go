package ffmpeg

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func need(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip("ffmpeg is not installed")
	}
}

// make lets ffmpeg invent a file.
func makeFile(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("ffmpeg", append(append([]string{"-loglevel", "error", "-f", "lavfi"}, args...), path)...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func near(got, want time.Duration) bool { return (got - want).Abs() < 150*time.Millisecond }

func TestVoice(t *testing.T) {
	need(t)
	recorded := makeFile(t, "a.ogg", "-i", "sine=d=2", "-c:a", "libopus")
	voice, err := Voice(context.Background(), recorded)
	if err != nil {
		t.Fatal(err)
	}
	// What the header of the app's own recordings says too: AAC-LC, 44.1 kHz, one channel.
	if voice[0] != 0xFF || voice[1]&0xF6 != 0xF0 || voice[2]&0xFC != 0x50 || voice[2]&1 != 0 || voice[3]>>6 != 1 {
		t.Errorf("the voice message begins with % x", voice[:4])
	}
	packed, err := PackVoice(context.Background(), voice)
	if err != nil {
		t.Fatal(err)
	}
	if string(packed[4:8]) != "ftyp" {
		t.Errorf("the packed voice message begins with %q", packed[:12])
	}
	if got := Duration(context.Background(), packed); !near(got, 2*time.Second) {
		t.Errorf("it is %v long, want 2s", got)
	}
}

func TestVideo(t *testing.T) {
	need(t)
	video, err := MP4(context.Background(), makeFile(t, "a.mov", "-i", "testsrc=d=1:s=1280x720:r=10", "-pix_fmt", "yuv420p"))
	if err != nil {
		t.Fatal(err)
	}
	if string(video[4:8]) != "ftyp" || string(video[8:12]) == "qt  " {
		t.Errorf("the video begins with %q", video[:12])
	}
	if got := Duration(context.Background(), video); !near(got, time.Second) {
		t.Errorf("it is %v long, want 1s", got)
	}
	preview, err := JPEG(context.Background(), video, 640)
	if err != nil {
		t.Fatal(err)
	}
	if size, err := jpeg.DecodeConfig(bytes.NewReader(preview)); err != nil || size.Width != 640 || size.Height != 360 {
		t.Errorf("the preview is %dx%d: %v", size.Width, size.Height, err)
	}
}

func TestAnimate(t *testing.T) {
	need(t)
	sprite := image.NewNRGBA(image.Rect(0, 0, 60, 20))
	for x := range 60 {
		sprite.Set(x, x%20, color.NRGBA{uint8(x * 4), 100, 200, 255})
	}
	var data bytes.Buffer
	if err := png.Encode(&data, sprite); err != nil {
		t.Fatal(err)
	}
	moving, err := Animate(context.Background(), data.Bytes(), 3, 1, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if string(moving[8:12]) != "WEBP" || bytes.Count(moving, []byte("ANMF")) != 3 {
		t.Errorf("%d pictures, want 3: %q", bytes.Count(moving, []byte("ANMF")), moving[:12])
	}
	// The canvas is the size of one picture, minus one.
	if i := bytes.Index(moving, []byte("VP8X")); i < 0 || moving[i+12] != 19 || moving[i+15] != 19 {
		t.Error("the pictures were not cut apart")
	}
}

// A stranger's sound may be a playlist, which makes ffmpeg read other files.
func TestPlaylist(t *testing.T) {
	need(t)
	secret := filepath.Join(t.TempDir(), "secret.aac")
	voice, err := Voice(context.Background(), makeFile(t, "a.wav", "-i", "sine=d=1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, voice, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := PackVoice(context.Background(), []byte("ffconcat version 1.0\nfile "+secret+"\n")); err == nil {
		t.Errorf("it followed a playlist and made %d bytes", len(got))
	}
}
