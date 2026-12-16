package media

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

func PrepareDirs(dir, outbox string) (string, error) {
	downloads := filepath.Join(dir, "downloads")
	for _, path := range []string{downloads, outbox} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return "", err
		}
	}
	if err := os.Chmod(downloads, 0700); err != nil {
		return "", err
	}
	realOutbox, err := filepath.EvalSymlinks(outbox)
	if err != nil {
		return "", err
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(realOutbox, realDir); err == nil && filepath.IsLocal(rel) {
		return "", errors.New("outbox must not contain the private store")
	}
	return realOutbox, nil
}

func LocalFile(root, path string, download bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("expected an absolute file path")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) || (download && filepath.Base(rel) != rel) {
		return "", errors.New("file outside the permitted media directory")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", errors.New("expected a nonempty regular media file")
	}
	if !download && info.Size() > MaxUpload {
		return "", errors.New("file exceeds the 64 MiB upload limit")
	}
	return path, nil
}

func process(ctx context.Context, timeout time.Duration, program string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	if _, err := cmd.Output(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", program, ctx.Err())
		}
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("install %s and add it to PATH", program)
		}
		if exit, ok := err.(*exec.ExitError); ok {
			return fmt.Errorf("%s failed: %s: %s", program, exit, strings.TrimSpace(string(exit.Stderr)))
		}
		return err
	}
	return nil
}

func ffmpeg(ctx context.Context, path string, output ...string) error {
	args := []string{"-nostdin", "-loglevel", "error", "-protocol_whitelist", "file,pipe",
		"-format_whitelist", "wav,ogg,mp3,mov,matroska,webm,flac,aac,avi,amr,aiff,image2,jpeg_pipe,png_pipe,webp_pipe,gif",
		"-i", path}
	return process(ctx, 90*time.Second, "ffmpeg", append(args, output...)...)
}

// Convert the validated outbox bytes, not a second read of a caller-controlled path.
func AnimatedGIF(ctx context.Context, data []byte) ([]byte, error) {
	dir, err := os.MkdirTemp("", "whatsapp-gif-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	input, output := filepath.Join(dir, "source.gif"), filepath.Join(dir, "loop.mp4")
	if err = os.WriteFile(input, data, 0600); err != nil {
		return nil, err
	}
	if err = ffmpeg(ctx, input, "-an", "-map_metadata", "-1", "-vf", "pad=ceil(iw/2)*2:ceil(ih/2)*2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "+faststart", "-fs", fmt.Sprint(MaxUpload+1), output); err != nil {
		return nil, err
	}
	return ReadUpload(dir, output)
}

// VoiceFile keeps converted audio inside the outbox until the upload completes.
func VoiceFile(ctx context.Context, root, raw string) (string, func(), error) {
	path, err := LocalFile(root, raw, false)
	if err != nil {
		return "", nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	header, err := io.ReadAll(io.LimitReader(f, 128))
	f.Close()
	if err != nil {
		return "", nil, err
	}
	if bytes.HasPrefix(header, []byte("OggS")) && bytes.Contains(header, []byte("OpusHead")) {
		return path, func() {}, nil
	}
	tmp, err := os.MkdirTemp(filepath.Dir(path), ".voice-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { os.RemoveAll(tmp) }
	converted := filepath.Join(tmp, "voice.ogg")
	if err = ffmpeg(ctx, path, "-vn", "-map_metadata", "-1", "-c:a", "libopus", "-ac", "1", "-b:a", "32k",
		"-ar", "48000", "-application", "voip", converted); err != nil {
		cleanup()
		return "", nil, err
	}
	return converted, cleanup, nil
}

func Preview(ctx context.Context, path string) ([][]byte, error) {
	tmp, err := os.MkdirTemp("", "whatsapp-preview-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err = ffmpeg(ctx, path, "-vf", `select=not(mod(n\,60)),scale=min(1024\,iw):-2`,
		"-fps_mode", "vfr", "-frames:v", "6", filepath.Join(tmp, "%02d.jpg")); err != nil {
		return nil, err
	}
	var frames [][]byte
	for n := 1; n <= 6; n++ {
		frame, err := os.ReadFile(filepath.Join(tmp, fmt.Sprintf("%02d.jpg", n)))
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return nil, err
		}
		frames = append(frames, frame)
	}
	if len(frames) == 0 {
		return nil, errors.New("no viewable frames")
	}
	return frames, nil
}

var languageCode = regexp.MustCompile(`^[a-zA-Z]{2,3}$|^auto$`)

func Transcribe(ctx context.Context, path, language string, translate bool) (map[string]any, error) {
	model := os.Getenv("WHATSAPP_WHISPER_MODEL")
	if info, err := os.Stat(model); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("set WHATSAPP_WHISPER_MODEL to a local whisper.cpp model file")
	}
	language = cmp.Or(language, "auto")
	if !languageCode.MatchString(language) {
		return nil, errors.New("expected a language code or auto")
	}
	tmp, err := os.MkdirTemp("", "whatsapp-transcribe-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	wav := filepath.Join(tmp, "audio.wav")
	if err = ffmpeg(ctx, path, "-vn", "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wav); err != nil {
		return nil, err
	}
	out := filepath.Join(tmp, "transcript")
	args := []string{"-m", model, "-f", wav, "-l", language, "-oj", "-of", out, "-np"}
	if translate {
		args = append(args, "-tr")
	}
	if err = process(ctx, 10*time.Minute, "whisper-cli", args...); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(out + ".json")
	if err != nil {
		return nil, err
	}
	return transcript(data)
}

func transcript(data []byte) (map[string]any, error) {
	var output struct {
		Result struct {
			Language string `json:"language"`
		} `json:"result"`
		Segments []struct {
			Text string `json:"text"`
		} `json:"transcription"`
	}
	if err := json.Unmarshal(data, &output); err != nil {
		return nil, err
	}
	if output.Result.Language == "" || output.Segments == nil {
		return nil, errors.New("invalid whisper-cli output")
	}
	var text strings.Builder
	for _, part := range output.Segments {
		text.WriteString(part.Text)
	}
	return map[string]any{"language": output.Result.Language, "text": strings.TrimSpace(text.String())}, nil
}
