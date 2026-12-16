package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"regexp"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types/events"
)

const maxUpload = 64 << 20

type media struct {
	typ, filename, mime, url, directPath string
	key, hash, encHash                   []byte
	length                               uint64
	duration                             uint32
	voice                                bool
	thumbnail                            []byte
}

var mediaTypes = map[string]whatsmeow.MediaType{
	"image": whatsmeow.MediaImage, "sticker": whatsmeow.MediaImage,
	"audio": whatsmeow.MediaAudio, "video": whatsmeow.MediaVideo, "document": whatsmeow.MediaDocument,
}

func (m media) GetMediaType() whatsmeow.MediaType { return mediaTypes[m.typ] }
func (m media) GetMediaKey() []byte               { return m.key }
func (m media) GetFileSHA256() []byte             { return m.hash }
func (m media) GetFileEncSHA256() []byte          { return m.encHash }
func (m media) GetDirectPath() string {
	if strings.Contains(m.directPath, "?") || m.url == "" {
		return m.directPath
	}
	// Old databases contain only the URL. Its signed query is part of the path.
	u, err := url.Parse(m.url)
	if err != nil || !strings.HasPrefix(u.Path, "/") || (m.directPath != "" && u.EscapedPath() != m.directPath) {
		return m.directPath
	}
	// Remove only the transport hint; re-encoding the query can invalidate the signature.
	var parts []string
	for _, part := range strings.Split(u.RawQuery, "&") {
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

func (r *record) attach(typ string, a attachment) *waE2E.ContextInfo {
	r.kind = typ
	r.typ, r.mime, r.url, r.directPath = typ, a.GetMimetype(), a.GetURL(), a.GetDirectPath()
	r.key, r.hash, r.encHash, r.length = a.GetMediaKey(), a.GetFileSHA256(), a.GetFileEncSHA256(), a.GetFileLength()
	if r.filename == "" {
		r.filename = typ + map[string]string{"image": ".jpg", "video": ".mp4", "audio": ".ogg", "sticker": ".webp"}[typ]
		if exts, _ := mime.ExtensionsByType(r.mime); len(exts) > 0 && r.mime != "image/jpeg" {
			r.filename = typ + exts[0]
		}
	}
	return a.GetContextInfo()
}

func (m media) message(text string, c *waE2E.ContextInfo) *waE2E.Message {
	msg := &waE2E.Message{}
	path := m.GetDirectPath()
	switch m.typ {
	case "image":
		msg.ImageMessage = &waE2E.ImageMessage{Caption: &text, Mimetype: &m.mime, URL: &m.url, DirectPath: &path,
			MediaKey: m.key, FileSHA256: m.hash, FileEncSHA256: m.encHash, FileLength: &m.length, ContextInfo: c, JPEGThumbnail: m.thumbnail}
	case "sticker":
		msg.StickerMessage = &waE2E.StickerMessage{Mimetype: &m.mime, URL: &m.url, DirectPath: &path,
			MediaKey: m.key, FileSHA256: m.hash, FileEncSHA256: m.encHash, FileLength: &m.length, ContextInfo: c}
	case "video":
		msg.VideoMessage = &waE2E.VideoMessage{Caption: &text, Mimetype: &m.mime, URL: &m.url, DirectPath: &path,
			MediaKey: m.key, FileSHA256: m.hash, FileEncSHA256: m.encHash, FileLength: &m.length, ContextInfo: c, Seconds: &m.duration}
	case "audio":
		msg.AudioMessage = &waE2E.AudioMessage{Mimetype: &m.mime, URL: &m.url, DirectPath: &path,
			MediaKey: m.key, FileSHA256: m.hash, FileEncSHA256: m.encHash, FileLength: &m.length, ContextInfo: c, Seconds: &m.duration, PTT: &m.voice}
	case "document":
		msg.DocumentMessage = &waE2E.DocumentMessage{Caption: &text, Mimetype: &m.mime, FileName: &m.filename, Title: &m.filename,
			URL: &m.url, DirectPath: &path, MediaKey: m.key, FileSHA256: m.hash, FileEncSHA256: m.encHash, FileLength: &m.length, ContextInfo: c}
	default:
		if c == nil {
			msg.Conversation = &text
		} else {
			msg.ExtendedTextMessage = &waE2E.ExtendedTextMessage{Text: &text, ContextInfo: c}
		}
	}
	return msg
}

func readUpload(root, path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("provide an absolute path inside the outbox")
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errors.New("file must be inside the outbox")
	}
	f, err := os.OpenInRoot(root, rel)
	if err != nil {
		return nil, fmt.Errorf("open outbox file: %w", err)
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > maxUpload {
		return nil, errors.New("expected a nonempty regular file up to 64 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxUpload+1))
	if len(data) > maxUpload {
		return nil, errors.New("file exceeds 64 MiB")
	}
	return data, err
}

func prepareUpload(path string, data []byte, voice, sticker bool) (media, error) {
	ext := strings.ToLower(filepath.Ext(path))
	m := media{filename: filepath.Base(path), typ: "document", voice: voice}
	m.mime = map[string]string{
		".pdf": "application/pdf", ".doc": "application/msword", ".xls": "application/vnd.ms-excel", ".ppt": "application/vnd.ms-powerpoint",
		".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
		".csv":  "text/csv", ".txt": "text/plain", ".zip": "application/zip", ".mp3": "audio/mpeg",
		".m4a": "audio/mp4", ".ogg": "audio/ogg", ".opus": "audio/ogg", ".webp": "image/webp",
	}[ext]
	if m.mime == "" {
		m.mime = strings.Split(mime.TypeByExtension(ext), ";")[0]
		if m.mime == "" {
			m.mime = "application/octet-stream"
		}
	}
	switch {
	case voice:
		m.typ, m.mime = "audio", "audio/ogg; codecs=opus"
		duration, err := opusDuration(data)
		if err != nil {
			return m, err
		}
		m.duration = duration
	case sticker:
		if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
			return m, errors.New("stickers require a WebP file")
		}
		m.typ, m.mime = "sticker", "image/webp"
	case ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".gif":
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 32_000_000 {
			return m, errors.New("invalid image or more than 32 megapixels")
		}
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return m, err
		}
		m.typ, m.mime = "image", "image/"+format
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
		m.thumbnail = out.Bytes()
	case ext == ".webp":
		m.typ = "image"
	case ext == ".mp4" || ext == ".mov" || ext == ".avi":
		m.typ = "video"
	case strings.HasPrefix(m.mime, "audio/"):
		m.typ = "audio"
	}
	return m, nil
}

func opusDuration(data []byte) (uint32, error) {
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

var safeExtension = regexp.MustCompile(`^\.[A-Za-z0-9]{1,10}$`)

func (r *record) cacheName() string {
	ext := filepath.Ext(r.filename)
	if !safeExtension.MatchString(ext) {
		ext = ".bin"
	}
	sum := sha256.Sum256([]byte(r.info.Chat.String() + "\x00" + r.info.ID + "\x00" + string(r.hash)))
	return fmt.Sprintf("%x%s", sum[:16], ext)
}

func (b *bridge) download(ctx context.Context, r *record) (string, error) {
	if r.GetMediaType() == "" {
		return "", errors.New("not a downloadable attachment; for replies use quoted_id")
	}
	name := r.cacheName()
	path := filepath.Join(b.dir, "downloads", name)
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer root.Close()
	if info, err := root.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return "", errors.New("invalid download cache entry")
		}
		if r.length == 0 || uint64(info.Size()) == r.length {
			return path, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if r.GetDirectPath() == "" || len(r.key) != 32 || len(r.hash) != 32 || len(r.encHash) != 32 {
		return "", errors.New("incomplete media metadata; request history from the phone")
	}
	tmp := ".part-" + randomToken()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer root.Remove(tmp)
	defer f.Close()
	err = b.network.DownloadToFile(ctx, r.media, f)
	if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) {
		if err = b.refreshMedia(ctx, r); err != nil {
			return "", err
		}
		if err = f.Truncate(0); err != nil {
			return "", err
		}
		if _, err = f.Seek(0, 0); err != nil {
			return "", err
		}
		err = b.network.DownloadToFile(ctx, r.media, f)
	}
	if err != nil {
		return "", errors.New("WhatsApp download failed; media may no longer be available")
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	if err = root.Rename(tmp, name); err != nil {
		return "", err
	}
	return path, nil
}

type retryKey struct{ chat, id string }

func (b *bridge) refreshMedia(ctx context.Context, r *record) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	key := retryKey{r.info.Chat.String(), r.info.ID}
	ch := make(chan *events.MediaRetry, 1)
	if _, loaded := b.retries.LoadOrStore(key, ch); loaded {
		return errors.New("already requesting this attachment; retry later")
	}
	defer b.retries.Delete(key)
	original := r.original()
	if err := b.client.SendMediaRetryReceipt(ctx, &original, r.key); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return errors.New("media expired and phone did not respond; keep the phone online and retry")
	case evt := <-ch:
		retry, err := whatsmeow.DecryptMediaRetryNotification(evt, r.key)
		if err != nil || retry.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || retry.GetDirectPath() == "" {
			return errors.New("phone could not restore expired media")
		}
		r.directPath = retry.GetDirectPath()
		_, err = b.db.ExecContext(ctx, "UPDATE messages SET direct_path=? WHERE chat_jid=? AND id=?", r.directPath, key.chat, key.id)
		return err
	}
}
