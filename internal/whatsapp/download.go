package whatsapp

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/DariuszPorowski/whatsapp-mcp/internal/store"
)

func (b *Device) download(ctx context.Context, r *store.Record) (string, error) {
	if r.GetMediaType() == "" {
		return "", errors.New("not a downloadable attachment; for replies use quoted_id")
	}
	name := r.CacheName()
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
		if r.Length == 0 || uint64(info.Size()) == r.Length {
			return path, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if r.GetDirectPath() == "" || len(r.Key) != 32 || len(r.Hash) != 32 || len(r.EncHash) != 32 {
		return "", errors.New("incomplete media metadata; request history from the phone")
	}
	tmp := ".part-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	defer root.Remove(tmp)
	defer f.Close()
	err = b.network.DownloadToFile(ctx, r.Attachment, f)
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
		err = b.network.DownloadToFile(ctx, r.Attachment, f)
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

func (b *Device) refreshMedia(ctx context.Context, r *store.Record) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	key := retryKey{r.Info.Chat.String(), r.Info.ID}
	ch := make(chan *events.MediaRetry, 1)
	if _, loaded := b.retries.LoadOrStore(key, ch); loaded {
		return errors.New("already requesting this attachment; retry later")
	}
	defer b.retries.Delete(key)
	original := r.Original()
	if err := b.client.SendMediaRetryReceipt(ctx, &original, r.Key); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return errors.New("media expired and phone did not respond; keep the phone online and retry")
	case evt := <-ch:
		retry, err := whatsmeow.DecryptMediaRetryNotification(evt, r.Key)
		if err != nil || retry.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || retry.GetDirectPath() == "" {
			return errors.New("phone could not restore expired media")
		}
		return r.UpdateDirectPath(ctx, b.db, retry.GetDirectPath())
	}
}
