package media

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"os/exec"
	"testing"
)

func TestAnimatedGIF(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("FFmpeg is optional")
	}
	palette := color.Palette{color.Black, color.White}
	frame := image.NewPaletted(image.Rect(0, 0, 5, 5), palette)
	next := image.NewPaletted(frame.Rect, palette)
	next.Pix[0] = 1
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{frame, next}, Delay: []int{10, 10}}); err != nil {
		t.Fatal(err)
	}
	out, err := AnimatedGIF(t.Context(), buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte("ftyp")) || !bytes.Contains(out, []byte("avc1")) {
		t.Fatal("expected H.264 in MP4")
	}
}

func TestWhisperResult(t *testing.T) {
	got, err := transcript([]byte(`{"result":{"language":"en"},"transcription":[{"text":" Hello"},{"text":" world."}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got["language"] != "en" || got["text"] != "Hello world." {
		t.Fatal(got)
	}
	if _, err := transcript([]byte("{}")); err == nil {
		t.Fatal("incomplete transcript accepted")
	}
}
