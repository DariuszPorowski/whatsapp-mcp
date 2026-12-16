package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/media"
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
	path, err := a.attachment(ctx, in, "image", "sticker", "video")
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
	path, err := a.attachment(ctx, in.Message, "audio", "video")
	if err != nil {
		return nil, err
	}
	return media.Transcribe(ctx, path, in.Language, in.Translate)
}
func (a *app) attachment(ctx context.Context, in Message, kinds ...string) (string, error) {
	data, err := a.call(ctx, "download", in.request())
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
