package media

import (
	"testing"
)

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
