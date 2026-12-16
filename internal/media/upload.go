package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
)

const MaxUpload = 64 << 20

type Attachment struct {
	Type, Filename, MIME, URL, DirectPath string
	Key, Hash, EncHash                    []byte
	Length                                uint64
	Duration                              uint32
	Voice                                 bool
	GIF                                   bool
	Thumbnail                             []byte
}

var mediaTypes = map[string]whatsmeow.MediaType{
	"image": whatsmeow.MediaImage, "sticker": whatsmeow.MediaImage,
	"audio": whatsmeow.MediaAudio, "video": whatsmeow.MediaVideo, "document": whatsmeow.MediaDocument,
}

func (m Attachment) GetMediaType() whatsmeow.MediaType { return mediaTypes[m.Type] }
func (m Attachment) GetMediaKey() []byte               { return m.Key }
func (m Attachment) GetFileSHA256() []byte             { return m.Hash }
func (m Attachment) GetFileEncSHA256() []byte          { return m.EncHash }
func (m Attachment) GetDirectPath() string {
	if strings.Contains(m.DirectPath, "?") || m.URL == "" {
		return m.DirectPath
	}
	// WhatsApp can put the signed query on the CDN URL rather than DirectPath.
	u, err := url.Parse(m.URL)
	if err != nil || !strings.HasPrefix(u.Path, "/") || (m.DirectPath != "" && u.EscapedPath() != m.DirectPath) {
		return m.DirectPath
	}
	// Remove only the transport hint; re-encoding the query can invalidate the signature.
	var parts []string
	for part := range strings.SplitSeq(u.RawQuery, "&") {
		if !strings.HasPrefix(part, "mms3=") {
			parts = append(parts, part)
		}
	}
	u.RawQuery = strings.Join(parts, "&")
	return u.RequestURI()
}

type attachment interface {
	whatsmeow.DownloadableMessage
	GetMimetype() string
	GetURL() string
	GetFileLength() uint64
	GetContextInfo() *waE2E.ContextInfo
}

func (r *Attachment) Attach(kind string, a attachment) *waE2E.ContextInfo {
	r.Type, r.MIME, r.URL, r.DirectPath = kind, a.GetMimetype(), a.GetURL(), a.GetDirectPath()
	r.Key, r.Hash, r.EncHash, r.Length = a.GetMediaKey(), a.GetFileSHA256(), a.GetFileEncSHA256(), a.GetFileLength()
	if r.Filename == "" {
		r.Filename = kind + map[string]string{"image": ".jpg", "video": ".mp4", "audio": ".ogg", "sticker": ".webp"}[kind]
		if exts, _ := mime.ExtensionsByType(r.MIME); len(exts) > 0 && r.MIME != "image/jpeg" {
			r.Filename = kind + exts[0]
		}
	}
	return a.GetContextInfo()
}

func (m Attachment) Message(text string, c *waE2E.ContextInfo) *waE2E.Message {
	msg := &waE2E.Message{}
	path := m.GetDirectPath()
	switch m.Type {
	case "image":
		msg.ImageMessage = &waE2E.ImageMessage{Caption: &text, Mimetype: &m.MIME, URL: &m.URL, DirectPath: &path,
			MediaKey: m.Key, FileSHA256: m.Hash, FileEncSHA256: m.EncHash, FileLength: &m.Length, ContextInfo: c, JPEGThumbnail: m.Thumbnail}
	case "sticker":
		msg.StickerMessage = &waE2E.StickerMessage{Mimetype: &m.MIME, URL: &m.URL, DirectPath: &path,
			MediaKey: m.Key, FileSHA256: m.Hash, FileEncSHA256: m.EncHash, FileLength: &m.Length, ContextInfo: c}
	case "video":
		msg.VideoMessage = &waE2E.VideoMessage{Caption: &text, Mimetype: &m.MIME, URL: &m.URL, DirectPath: &path,
			MediaKey: m.Key, FileSHA256: m.Hash, FileEncSHA256: m.EncHash, FileLength: &m.Length, ContextInfo: c, Seconds: &m.Duration, GifPlayback: &m.GIF}
	case "audio":
		msg.AudioMessage = &waE2E.AudioMessage{Mimetype: &m.MIME, URL: &m.URL, DirectPath: &path,
			MediaKey: m.Key, FileSHA256: m.Hash, FileEncSHA256: m.EncHash, FileLength: &m.Length, ContextInfo: c, Seconds: &m.Duration, PTT: &m.Voice}
	case "document":
		msg.DocumentMessage = &waE2E.DocumentMessage{Caption: &text, Mimetype: &m.MIME, FileName: &m.Filename, Title: &m.Filename,
			URL: &m.URL, DirectPath: &path, MediaKey: m.Key, FileSHA256: m.Hash, FileEncSHA256: m.EncHash, FileLength: &m.Length, ContextInfo: c}
	default:
		if c == nil {
			msg.Conversation = &text
		} else {
			msg.ExtendedTextMessage = &waE2E.ExtendedTextMessage{Text: &text, ContextInfo: c}
		}
	}
	return msg
}

func ReadUpload(root, path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("provide an absolute path inside the outbox")
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		// LocalFile resolves the attachment, but the configured outbox may
		// still use a Windows short name (e.g. RUNNER~1) or a directory link.
		root, err = filepath.EvalSymlinks(root)
		if err != nil {
			return nil, fmt.Errorf("resolve outbox: %w", err)
		}
		rel, err = filepath.Rel(root, path)
	}
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errors.New("file must be inside the outbox")
	}
	f, err := os.OpenInRoot(root, rel)
	if err != nil {
		return nil, fmt.Errorf("open outbox file: %w", err)
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > MaxUpload {
		return nil, errors.New("expected a nonempty regular file up to 64 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxUpload+1))
	if len(data) > MaxUpload {
		return nil, errors.New("file exceeds 64 MiB")
	}
	return data, err
}

func PrepareUpload(path string, data []byte, voice, sticker bool) (Attachment, error) {
	ext := strings.ToLower(filepath.Ext(path))
	m := Attachment{Filename: filepath.Base(path), Type: "document", Voice: voice}
	m.MIME = map[string]string{
		".pdf": "application/pdf", ".doc": "application/msword", ".xls": "application/vnd.ms-excel", ".ppt": "application/vnd.ms-powerpoint",
		".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
		".csv":  "text/csv", ".txt": "text/plain", ".zip": "application/zip", ".mp3": "audio/mpeg",
		".m4a": "audio/mp4", ".ogg": "audio/ogg", ".opus": "audio/ogg", ".webp": "image/webp",
	}[ext]
	if m.MIME == "" {
		m.MIME = strings.Split(mime.TypeByExtension(ext), ";")[0]
		if m.MIME == "" {
			m.MIME = "application/octet-stream"
		}
	}
	switch {
	case voice:
		m.Type, m.MIME = "audio", "audio/ogg; codecs=opus"
		duration, err := OpusDuration(data)
		if err != nil {
			return m, err
		}
		m.Duration = duration
	case sticker:
		if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
			return m, errors.New("stickers require a WebP file")
		}
		m.Type, m.MIME = "sticker", "image/webp"
	case ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".gif":
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 32_000_000 {
			return m, errors.New("invalid image or more than 32 megapixels")
		}
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return m, err
		}
		m.Type, m.MIME = "image", "image/"+format
		scale := max(1, (max(cfg.Width, cfg.Height)+95)/96)
		thumb := image.NewRGBA(image.Rect(0, 0, max(1, cfg.Width/scale), max(1, cfg.Height/scale)))
		for y := 0; y < thumb.Bounds().Dy(); y++ {
			for x := 0; x < thumb.Bounds().Dx(); x++ {
				thumb.Set(x, y, img.At(x*scale, y*scale))
			}
		}
		var out bytes.Buffer
		if err := jpeg.Encode(&out, thumb, nil); err != nil {
			return m, err
		}
		m.Thumbnail = out.Bytes()
	case ext == ".webp":
		m.Type = "image"
	case ext == ".mp4" || ext == ".mov" || ext == ".avi":
		m.Type = "video"
	case strings.HasPrefix(m.MIME, "audio/"):
		m.Type = "audio"
	}
	return m, nil
}

func OpusDuration(data []byte) (uint32, error) {
	var last, skip uint64
	invalid := errors.New("invalid or truncated Ogg Opus voice note")
	for first := true; len(data) > 0; first = false {
		if len(data) < 27 || string(data[:4]) != "OggS" {
			return 0, invalid
		}
		start := 27 + int(data[26])
		if start > len(data) {
			return 0, invalid
		}
		end := start
		for _, n := range data[27:start] {
			end += int(n)
		}
		if end > len(data) {
			return 0, invalid
		}
		if first {
			header := data[start:end]
			if len(header) < 19 || string(header[:8]) != "OpusHead" {
				return 0, invalid
			}
			skip = uint64(binary.LittleEndian.Uint16(header[10:12]))
		}
		if n := binary.LittleEndian.Uint64(data[6:14]); n != ^uint64(0) {
			last = n
		}
		data = data[end:]
	}
	// Ogg Opus granule positions always use a 48 kHz clock.
	if last <= skip || last-skip > uint64(^uint32(0))*48000 {
		return 0, invalid
	}
	return uint32((last - skip + 47999) / 48000), nil
}
