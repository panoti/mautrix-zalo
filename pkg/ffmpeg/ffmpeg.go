// Package ffmpeg converts sound and pictures with the program ffmpeg.
package ffmpeg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Timeout is for one conversion.
const Timeout = 2 * time.Minute

// run gives data to ffmpeg as a file and returns the file it writes. ending is that of the result, "" for none.
// input are the options before the file: name the format there if the data comes from a stranger, because ffmpeg also
// knows playlists, which make it read other files.
func run(ctx context.Context, data []byte, ending string, input []string, output ...string) (result []byte, log string, err error) {
	dir, err := os.MkdirTemp("", "zalo-ffmpeg-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)
	from, to := filepath.Join(dir, "in"), filepath.Join(dir, "out"+ending)
	if err := os.WriteFile(from, data, 0o600); err != nil {
		return nil, "", err
	}
	args := append([]string{"-hide_banner", "-nostdin", "-y", "-threads", "1", "-protocol_whitelist", "file"}, input...)
	args = append(append(args, "-i", from), output...)
	if ending != "" {
		args = append(args, "-threads", "1", to)
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	command := exec.CommandContext(ctx, "ffmpeg", args...)
	var messages bytes.Buffer
	command.Stderr = &messages
	err = command.Run()
	log = messages.String()
	if ending == "" {
		return nil, log, nil // without a result it always complains
	}
	if err != nil {
		lines := strings.Split(strings.TrimSpace(log), "\n")
		return nil, log, fmt.Errorf("ffmpeg: %w: %s", err, lines[len(lines)-1])
	}
	result, err = os.ReadFile(to)
	if err == nil && len(result) == 0 {
		err = errors.New("ffmpeg: the result is empty")
	}
	return result, log, err
}

// PackVoice puts the bare AAC of a Zalo voice message into an M4A file, so that apps can show its length and jump in it.
func PackVoice(ctx context.Context, aac []byte) ([]byte, error) {
	result, _, err := run(ctx, aac, ".m4a", []string{"-f", "aac"}, "-vn", "-c:a", "copy", "-movflags", "+faststart")
	return result, err
}

// Voice turns any sound into what the Zalo app itself records: bare AAC with one channel.
func Voice(ctx context.Context, sound []byte) ([]byte, error) {
	result, _, err := run(ctx, sound, ".aac", nil, "-vn", "-ac", "1", "-ar", "44100", "-c:a", "aac", "-b:a", "64k", "-f", "adts")
	return result, err
}

// JPEG turns any picture, or the start of a video, into a JPEG that is not wider than width. 0 keeps the size.
func JPEG(ctx context.Context, picture []byte, width int) ([]byte, error) {
	args := []string{"-an", "-frames:v", "1", "-q:v", "3"}
	if width > 0 {
		args = append(args, "-vf", fmt.Sprintf(`scale=min(%d\,iw):-2`, width))
	}
	result, _, err := run(ctx, picture, ".jpg", nil, append(args, "-update", "1")...)
	return result, err
}

// MP4 puts a QuickTime video into an MP4 file without changing the picture or the sound.
func MP4(ctx context.Context, video []byte) ([]byte, error) {
	result, _, err := run(ctx, video, ".mp4", []string{"-f", "mov"}, "-map", "0:v:0", "-map", "0:a:0?", "-c", "copy", "-movflags", "+faststart")
	return result, err
}

// Animate makes a moving WebP of a PNG that has the pictures side by side, in columns and rows.
func Animate(ctx context.Context, sprite []byte, columns, rows int, each time.Duration) ([]byte, error) {
	rate := fmt.Sprintf("1000/%d", max(each.Milliseconds(), 20))
	result, _, err := run(ctx, sprite, ".webp", []string{"-f", "png_pipe"},
		"-vf", fmt.Sprintf("untile=%dx%d,setpts=N/(%s)/TB", columns, rows, rate), "-r", rate,
		"-c:v", "libwebp_anim", "-lossless", "0", "-q:v", "80", "-loop", "0")
	return result, err
}

var durationLine = regexp.MustCompile(`Duration: (\d+):(\d\d):(\d\d)\.(\d\d)`)

// Duration returns how long a sound or a video is, or 0.
func Duration(ctx context.Context, data []byte) time.Duration {
	_, log, err := run(ctx, data, "", nil)
	found := durationLine.FindStringSubmatch(log)
	if err != nil || found == nil {
		return 0
	}
	var parts [4]int
	for i := range parts {
		parts[i], _ = strconv.Atoi(found[i+1])
	}
	return time.Duration(parts[0])*time.Hour + time.Duration(parts[1])*time.Minute + time.Duration(parts[2])*time.Second +
		time.Duration(parts[3])*10*time.Millisecond
}
