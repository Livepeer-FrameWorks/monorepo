package knowledge

import (
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/go-rod/stealth"
)

const (
	renderTimeout     = 30 * time.Second
	renderStableDur   = 500 * time.Millisecond
	maxConcurrentTabs = 3
)

// blockedResourceTypes lists network resource types the renderer skips
// to save bandwidth, memory, and speed up page loads.
var blockedResourceTypes = []proto.NetworkResourceType{
	proto.NetworkResourceTypeImage,
	proto.NetworkResourceTypeFont,
	proto.NetworkResourceTypeStylesheet,
	proto.NetworkResourceTypeMedia,
}

var validatedResourceTypes = []proto.NetworkResourceType{
	proto.NetworkResourceTypeDocument,
	proto.NetworkResourceTypeXHR,
	proto.NetworkResourceTypeFetch,
	proto.NetworkResourceTypeOther,
	proto.NetworkResourceTypeScript,
}

// RodRenderer renders JavaScript-heavy pages via a headless Chromium instance
// managed by Rod. Create with NewRodRenderer; call Close when done.
type RodRenderer struct {
	browser *rod.Browser
	proxy   *renderProxy
	tabSem  chan struct{}
}

// newRenderLauncher returns the launcher of a browser that connects only
// through the proxy at proxyAddr, loopback names included, and sends no UDP of
// its own.
func newRenderLauncher(proxyAddr string) *launcher.Launcher {
	return launcher.New().
		Headless(true).
		Set("disable-gpu").
		Set("no-sandbox").
		Set("proxy-server", proxyAddr).
		Set("proxy-bypass-list", "<-loopback>").
		Set("disable-quic").
		Set("force-webrtc-ip-handling-policy", "disable_non_proxied_udp").
		Set("webrtc-ip-handling-policy", "disable_non_proxied_udp")
}

// NewRodRenderer launches a headless Chromium process via Rod's launcher.
// Returns an error if Chrome/Chromium cannot be started.
func NewRodRenderer() (*RodRenderer, error) {
	proxy, err := startRenderProxy()
	if err != nil {
		return nil, err
	}
	browser, err := launchRenderBrowser(proxy.addr)
	if err != nil {
		proxy.close()
		return nil, err
	}
	return &RodRenderer{
		browser: browser,
		proxy:   proxy,
		tabSem:  make(chan struct{}, maxConcurrentTabs),
	}, nil
}

func launchRenderBrowser(proxyAddr string) (*rod.Browser, error) {
	l := newRenderLauncher(proxyAddr)

	// Prefer system-installed Chromium (e.g. Alpine's `apk add chromium`)
	// over Rod's auto-download, which fails in minimal containers.
	if bin, err := exec.LookPath("chromium-browser"); err == nil {
		l = l.Bin(bin)
	} else if bin, err := exec.LookPath("chromium"); err == nil {
		l = l.Bin(bin)
	}

	u, err := l.Launch()
	if err != nil {
		return nil, fmt.Errorf("launch headless browser: %w", err)
	}

	browser := rod.New().ControlURL(u)
	if err := browser.Connect(); err != nil {
		return nil, fmt.Errorf("connect to headless browser: %w", err)
	}

	return browser, nil
}

// Render navigates to pageURL, waits for JS to execute and the DOM to
// stabilize, then returns the rendered HTML.
func (r *RodRenderer) Render(ctx context.Context, pageURL string) (string, error) {
	select {
	case r.tabSem <- struct{}{}:
		defer func() { <-r.tabSem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}

	page, err := stealth.Page(r.browser)
	if err != nil {
		return "", fmt.Errorf("create tab: %w", err)
	}
	defer page.Close()

	renderCtx, cancel := context.WithTimeout(ctx, renderTimeout)
	defer cancel()
	page = page.Context(renderCtx)

	// Block unnecessary resources (images, fonts, CSS, media)
	router := page.HijackRequests()
	for _, rt := range blockedResourceTypes {
		rt := rt
		_ = router.Add("*", rt, func(h *rod.Hijack) {
			h.Response.Fail(proto.NetworkErrorReasonBlockedByClient)
		})
	}
	for _, rt := range validatedResourceTypes {
		rt := rt
		_ = router.Add("*", rt, func(h *rod.Hijack) {
			if !allowRenderURL(renderCtx, h.Request.URL().String()) {
				h.Response.Fail(proto.NetworkErrorReasonBlockedByClient)
				return
			}
			h.ContinueRequest(&proto.FetchContinueRequest{})
		})
	}
	go router.Run()
	defer router.MustStop()

	if navErr := page.Navigate(pageURL); navErr != nil {
		return "", fmt.Errorf("navigate to %s: %w", pageURL, navErr)
	}

	// WaitStable waits until the page DOM stops changing for the given
	// duration — replaces the blind 2s sleep used by the old chromedp renderer.
	_ = page.WaitStable(renderStableDur)

	html, err := page.HTML()
	if err != nil {
		return "", fmt.Errorf("get HTML from %s: %w", pageURL, err)
	}

	return html, nil
}

func allowRenderURL(ctx context.Context, rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		_, err := validateCrawlURLWithContext(ctx, rawURL)
		return err == nil
	case "about", "data", "blob":
		return true
	default:
		return false
	}
}

// Close shuts down the headless browser process.
func (r *RodRenderer) Close() {
	_ = r.browser.Close()
	r.proxy.close()
}
