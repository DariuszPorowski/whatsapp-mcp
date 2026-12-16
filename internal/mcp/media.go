package mcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/media"
	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

type Upload struct {
	Send
	Path string `json:"media_path" jsonschema:"Absolute path inside the configured outbox"`
}

type fileInput struct {
	Upload
	Caption string `json:"caption,omitempty"`
	Sticker bool   `json:"sticker,omitempty"`
}

type transcriptionInput struct {
	Message
	Language  string `json:"language,omitempty" jsonschema:"Language code; defaults to auto detection"`
	Translate bool   `json:"translate_to_english,omitempty"`
	Cache     bool   `json:"cache,omitempty" jsonschema:"Save and reuse this transcript in the local index (off by default)"`
	SkipRetry bool   `json:"skip_retry,omitempty"`
}

type voiceBatch struct {
	Chat
	Limit        *int   `json:"limit,omitempty" jsonschema:"1..10 notes (default 5)"`
	Page         int    `json:"page,omitempty"`
	Transcribe   bool   `json:"transcribe,omitempty" jsonschema:"Run whisper locally and cache transcripts for reuse"`
	Language     string `json:"language,omitempty"`
	Translate    bool   `json:"translate_to_english,omitempty"`
	RetryExpired bool   `json:"retry_expired,omitempty" jsonschema:"Ask phone to restore expired media; skipped by default"`
}

func (a *app) sendFile(ctx context.Context, in fileInput) (row, error) {
	path, err := media.LocalFile(a.cfg.Outbox, in.Path, false)
	if err != nil {
		return nil, err
	}
	return a.call(ctx, "send", request{Recipient: in.Recipient, Reply: in.Reply, MediaPath: path, Text: in.Caption, Sticker: in.Sticker})
}

func (a *app) sendVoice(ctx context.Context, in Upload) (row, error) {
	path, cleanup, err := media.VoiceFile(ctx, a.cfg.Outbox, in.Path)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return a.call(ctx, "send", request{Recipient: in.Recipient, Reply: in.Reply, MediaPath: path, Voice: true})
}

func (a *app) preview(ctx context.Context, _ *sdk.CallToolRequest, in Message) (*sdk.CallToolResult, any, error) {
	path, err := a.attachment(ctx, in, false, "image", "sticker", "video")
	if err != nil {
		return nil, nil, err
	}
	frames, err := media.Preview(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	res := &sdk.CallToolResult{}
	for _, frame := range frames {
		res.Content = append(res.Content, &sdk.ImageContent{Data: frame, MIMEType: "image/jpeg"})
	}
	return res, nil, nil
}

func (a *app) transcribe(ctx context.Context, in transcriptionInput) (row, error) {
	var key store.TranscriptKey
	if in.Cache {
		path := os.Getenv("WHATSAPP_WHISPER_MODEL")
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("set WHATSAPP_WHISPER_MODEL to a local whisper.cpp model file")
		}
		full, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		key = store.TranscriptKey{Chat: in.JID, ID: in.ID, Model: fmt.Sprintf("%s:%d:%d", full, info.Size(), info.ModTime().UnixNano()), Language: cmp.Or(in.Language, "auto"), Translate: in.Translate}
		cached, err := a.index.Transcript(ctx, &key)
		if err != nil || cached != nil {
			return cached, err
		}
	}
	path, err := a.attachment(ctx, in.Message, in.SkipRetry, "audio", "video")
	if err != nil {
		return nil, err
	}
	out, err := media.Transcribe(ctx, path, in.Language, in.Translate)
	if err != nil {
		return nil, err
	}
	if in.Cache {
		if err = key.Save(ctx, a.cfg.StoreDir, out["language"].(string), out["text"].(string)); err != nil {
			return nil, err
		}
		out["cached"] = false
	}
	return out, nil
}

func (a *app) voiceNotes(ctx context.Context, req *sdk.CallToolRequest, in voiceBatch) (*sdk.CallToolResult, row, error) {
	n := value(in.Limit, 5)
	if in.JID == "" || n < 1 || n > 10 || in.Page < 0 || in.Page > 1_000_000 {
		return nil, nil, errors.New("choose a chat, a page from 0 to 1000000 and 1..10 voice notes")
	}
	notes, err := a.index.Messages(ctx, store.MessageList{Chat: in.JID, VoiceOnly: true, IncludeContext: new(false), Page: store.Page{Limit: &n, Number: in.Page}})
	if err != nil {
		return nil, nil, err
	}
	results := make([]row, 0, len(notes))
	failed := 0
	for i, note := range notes {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		msg := Message{Chat: in.Chat, ID: note["id"].(string)}
		entry := row{"message_id": msg.ID}
		if in.Transcribe {
			data, e := a.transcribe(ctx, transcriptionInput{Message: msg, Language: in.Language, Translate: in.Translate, Cache: true, SkipRetry: !in.RetryExpired})
			err = e
			if err == nil {
				entry["cached"], entry["language"] = data["cached"], data["language"]
				text := []rune(data["text"].(string))
				entry["preview"] = string(text[:min(len(text), 200)])
				entry["truncated"] = len(text) > 200
			}
		} else {
			entry["file_path"], err = a.attachment(ctx, msg, !in.RetryExpired, "audio")
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			entry["error"] = err.Error()
			failed++
		}
		results = append(results, entry)
		if token := req.Params.GetProgressToken(); token != nil {
			if err = req.Session.NotifyProgress(ctx, &sdk.ProgressNotificationParams{ProgressToken: token, Progress: float64(i + 1), Total: float64(len(notes)), Message: "Processing voice notes"}); err != nil {
				return nil, nil, err
			}
		}
	}
	out := row{"items": results, "processed": len(notes), "failed": failed}
	if len(notes) == n {
		out["next_page"] = in.Page + 1
	}
	return nil, out, nil
}

func (a *app) attachment(ctx context.Context, in Message, skipRetry bool, kinds ...string) (string, error) {
	q := in.request()
	q.SkipRetry = skipRetry
	data, err := a.call(ctx, "download", q)
	if err != nil {
		return "", err
	}
	kind, _ := data["media_type"].(string)
	if !slices.Contains(kinds, kind) {
		return "", fmt.Errorf("expected a downloaded %s attachment", strings.Join(kinds, " or "))
	}
	path, _ := data["file_path"].(string)
	return media.LocalFile(filepath.Join(a.cfg.StoreDir, "downloads"), path, true)
}
