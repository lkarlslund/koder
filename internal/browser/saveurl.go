package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"

	"github.com/lkarlslund/koder/internal/browserapi"
)

// saveURLTimeout bounds one file fetch; files can take far longer than a
// browser operation.
const saveURLTimeout = 10 * time.Minute

// SaveURL fetches a URL the way the selected tab would: with the tab's
// cookies for that URL, its user agent, and its page as the referer. It
// reaches signed and cookie-gated files that a script in the page cannot
// fetch across origins, without handing the cookies to the model.
func (m *Manager) SaveURL(ctx context.Context, chat browserapi.Chat, rawURL string, limit int64) (browserapi.Binary, error) {
	target, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return browserapi.Binary{}, errors.New("save_url needs an absolute http or https URL")
	}
	_, tabCtx, err := m.ownedSelected(ctx, chat)
	if err != nil {
		return browserapi.Binary{}, err
	}
	var cookies []*network.Cookie
	var userAgent, referer string
	opCtx, cancel := m.operationContext(ctx, tabCtx)
	err = chromedp.Run(opCtx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			var cookieErr error
			cookies, cookieErr = network.GetCookies().WithURLs([]string{target.String()}).Do(ctx)
			return cookieErr
		}),
		chromedp.Evaluate(`navigator.userAgent`, &userAgent),
		chromedp.Location(&referer),
	)
	cancel()
	if err != nil {
		return browserapi.Binary{}, fmt.Errorf("read the tab's cookies: %w", err)
	}

	fetchCtx, cancelFetch := context.WithTimeout(ctx, saveURLTimeout)
	defer cancelFetch()
	request, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, target.String(), nil)
	if err != nil {
		return browserapi.Binary{}, err
	}
	if userAgent != "" {
		request.Header.Set("User-Agent", userAgent)
	}
	if strings.HasPrefix(referer, "http") {
		request.Header.Set("Referer", referer)
	}
	for _, cookie := range cookies {
		request.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	client := &http.Client{
		// A redirect to another site keeps the request's headers but must
		// not carry this site's cookies there.
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			if next.URL.Hostname() != via[0].URL.Hostname() {
				next.Header.Del("Cookie")
			}
			return nil
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return browserapi.Binary{}, fmt.Errorf("fetch %s: %w", target.Redacted(), err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return browserapi.Binary{}, fmt.Errorf("fetch %s: the server answered %s", target.Redacted(), response.Status)
	}
	if response.ContentLength > limit {
		return browserapi.Binary{}, fmt.Errorf("the file is %d bytes, over the %d byte limit", response.ContentLength, limit)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return browserapi.Binary{}, fmt.Errorf("fetch %s: %w", target.Redacted(), err)
	}
	if int64(len(data)) > limit {
		return browserapi.Binary{}, fmt.Errorf("the file is over the %d byte limit", limit)
	}
	mimeType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return browserapi.Binary{Name: savedFileName(response), MIME: mimeType, Data: data}, nil
}

// savedFileName names a fetched file after the server's Content-Disposition,
// or the last part of the final URL's path.
func savedFileName(response *http.Response) string {
	if _, params, err := mime.ParseMediaType(response.Header.Get("Content-Disposition")); err == nil {
		if name := path.Base(strings.ReplaceAll(params["filename"], "\\", "/")); name != "" && name != "." && name != "/" {
			return name
		}
	}
	if name := path.Base(response.Request.URL.Path); name != "" && name != "." && name != "/" {
		return name
	}
	return "download"
}
