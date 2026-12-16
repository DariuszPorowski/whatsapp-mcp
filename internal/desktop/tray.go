package desktop

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"time"

	"github.com/gogpu/systray"
)

const title = "WhatsApp MCP"

type loginState string

const (
	loginOff   loginState = "off"
	loginOn    loginState = "on"
	loginStale loginState = "stale"
)

type loginItem interface {
	status() (loginState, error)
	set(bool) error
}

func (c *controller) loginStatus() (loginState, error) {
	c.startupMu.Lock()
	defer c.startupMu.Unlock()
	if c.startupErr != nil {
		return "", c.startupErr
	}
	return c.startup.status()
}

func (c *controller) setLogin(enabled bool) error {
	c.startupMu.Lock()
	defer c.startupMu.Unlock()
	if c.startupErr != nil {
		return c.startupErr
	}
	return c.startup.set(enabled)
}

func (c *controller) runUI(ctx context.Context, login bool) error {
	tray, err := systray.New(&systray.Options{ID: "whatsapp-mcp"})
	if err != nil {
		if err = c.open(""); err != nil {
			return fmt.Errorf("cannot open desktop controls: %w", err)
		}
		<-ctx.Done()
		return nil
	}
	menu := systray.NewMenu()
	status := menu.Add("Connecting", nil)
	status.SetDisabled(true)
	menu.Add("Open WhatsApp MCP", func() { go c.show("") })
	menu.Add("Catch up", func() { go c.show("?view=review") })
	follow := menu.Add("Follow-ups", func() { go c.show("?view=follow") })
	drafts := menu.Add("Review drafts", func() { go c.show("?view=drafts") })
	menu.Add("Set up MCP client", func() { go c.show("?setup") })
	retry := menu.Add("Try again", func() {
		go func() {
			if err := c.retryPairing(); err != nil {
				Alert(err)
				return
			}
			c.show("")
		}()
	})
	retry.SetDisabled(true)
	menu.AddSeparator()
	start := menu.AddCheckbox("Start at sign-in", false, nil)
	start.SetOnClick(func() {
		go func() {
			state, err := c.loginStatus()
			if err == nil {
				err = c.setLogin(state != loginOn)
			}
			if err != nil {
				Alert(err)
			}
		}()
	})
	menu.AddSeparator()
	menu.Add("Quit WhatsApp MCP", c.quit)
	tray.SetIcon(icon()).SetTooltip(title).SetMenu(menu)
	tray.OnClick(func() { go c.show("") })
	tray.OnMenuOpen(func() {
		s := c.snapshot()
		status.SetLabel(s.Status)
		retry.SetDisabled(s.Failure == "")
		state, err := c.loginStatus()
		if state == loginStale {
			start.SetLabel("Repair startup")
		} else {
			start.SetLabel("Start at sign-in")
		}
		start.SetChecked(state == loginOn)
		start.SetDisabled(err != nil)
	})
	tray.Show()
	monitor, stopMonitor := context.WithCancel(ctx)
	defer stopMonitor()
	go func() {
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		lastDue, lastDrafts := 0, 0
		for {
			due, count, err := c.api.Workspace.Counts(monitor)
			if err != nil {
				if monitor.Err() != nil {
					return
				}
				log.Printf("Review notifications: %v", err)
			} else {
				follow.SetLabel(fmt.Sprintf("Follow-ups (%d due)", due))
				drafts.SetLabel(fmt.Sprintf("Review drafts (%d)", count))
				if due > lastDue || count > lastDrafts {
					tray.ShowNotification(title, fmt.Sprintf("%d follow-ups due, %d drafts to review. Open the tray to review them.", due, count))
				}
				lastDue, lastDrafts = due, count
			}
			select {
			case <-monitor.Done():
				return
			case <-tick.C:
			}
		}
	}()
	if !login || !hasTray() {
		go c.show("")
	}
	stop := context.AfterFunc(ctx, tray.Remove)
	defer stop()
	return tray.Run()
}

// A simple chat silhouette stays legible at small taskbar sizes.
func icon() []byte {
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			dx, dy := x-32, y-30
			if dx*dx+dy*dy < 29*29 || (y > 39 && x > 5 && x < 28 && y < 64-x/2) {
				img.SetNRGBA(x, y, color.NRGBA{R: 0x08, G: 0x83, B: 0x62, A: 255})
			}
			for _, cx := range []int{18, 32, 46} {
				if (x-cx)*(x-cx)+dy*dy < 25 {
					img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}
