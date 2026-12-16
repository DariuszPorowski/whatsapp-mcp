//go:build darwin || linux

package desktop

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

func Prepare() {}

func openBrowser(url string) error {
	cmd := exec.Command(opener, url)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			Alert(err)
		}
	}()
	return nil
}

type loginFile struct {
	path    string
	content string
}

func (item loginFile) enabled() (bool, error) {
	info, err := os.Lstat(item.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("unexpected startup file type")
	}
	return true, nil
}

func (item loginFile) set(enabled bool) error {
	if !enabled {
		err := os.Remove(item.path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	dir := filepath.Dir(item.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".whatsapp-mcp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(item.content)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), item.path)
}
