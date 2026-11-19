package wechat

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

const (
	qrLoginDefaultTimeout  = 480 * time.Second
	qrLoginPollInterval    = 1 * time.Second
	maxQRRefreshCount      = 3
	ticketRefreshMarginSec = 60
	acctwebTimeout         = 10 * time.Second
)

var hexTicketRE = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// QRLoginOptions configures the interactive WeChat QR-code login flow.
type QRLoginOptions struct {
	BaseURL       string        // Defaults to DefaultBaseURL (https://ilinkai.weixin.qq.com)
	AcctwebOrigin string        // Defaults to DefaultAcctwebOrigin (https://weixin110.qq.com)
	BotType       string        // Defaults to DefaultBotType ("3")
	RouteTag      string        // Optional SKRouteTag / _cradle_hostname
	LocalTokens   []string      // Existing local bot tokens (optional)
	OtherOwner    bool          // If true, run weixin110 real-name auth first
	Timeout       time.Duration // Overall deadline; defaults to 480s
	PollInterval  time.Duration // Sleep between status polls; defaults to 1s
	Out           io.Writer     // Output writer; defaults to os.Stdout
	In            io.Reader     // Input reader for PIN prompts; defaults to os.Stdin
	HTTPDo        func(ctx context.Context, req *http.Request) (*http.Response, error)
}

// QRLoginResult is returned upon completing QR-code login.
type QRLoginResult struct {
	Connected        bool
	AlreadyConnected bool
	BotToken         string
	AccountID        string // ilink_bot_id
	BaseURL          string // effective API baseurl
	UserID           string // scanning user's ilink_user_id
	Message          string
}

// RenderTerminalQR renders a compact Unicode half-block QR code for text into w.
func RenderTerminalQR(w io.Writer, content string) error {
	qr, err := qrcode.New(content, qrcode.Medium)
	if err != nil {
		return err
	}
	bitmap := qr.Bitmap()
	if len(bitmap) == 0 {
		return errors.New("empty qr bitmap")
	}
	// Add a 1-module quiet zone around the QR matrix.
	rows := len(bitmap) + 2
	cols := len(bitmap[0]) + 2
	at := func(r, c int) bool {
		if r <= 0 || r >= rows-1 || c <= 0 || c >= cols-1 {
			return false
		}
		return bitmap[r-1][c-1]
	}

	var b strings.Builder
	for r := 0; r < rows; r += 2 {
		for c := 0; c < cols; c++ {
			top := at(r, c)
			bot := false
			if r+1 < rows {
				bot = at(r+1, c)
			}
			// Invert for dark-on-light terminals vs standard white background:
			// Use full/half block for dark modules (standard terminal QR convention).
			switch {
			case top && bot:
				b.WriteString("█")
			case top && !bot:
				b.WriteString("▀")
			case !top && bot:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteByte('\n')
	}
	_, err = io.WriteString(w, b.String())
	return err
}

func displayQRCode(w io.Writer, content string) {
	if err := RenderTerminalQR(w, content); err != nil {
		_, _ = fmt.Fprintf(w, "(Unable to render terminal QR code: %v)\n", err)
	}
	_, _ = fmt.Fprintf(w, "If the QR code does not scan, open this URL:\n%s\n\n", content)
}

// RunQRLogin executes the interactive WeChat iLink Bot QR-code bind flow.
func RunQRLogin(ctx context.Context, opts QRLoginOptions) (*QRLoginResult, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	botType := strings.TrimSpace(opts.BotType)
	if botType == "" {
		botType = DefaultBotType
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = qrLoginDefaultTimeout
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = qrLoginPollInterval
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}
	reader := bufio.NewReader(in)

	client := NewClient(baseURL, "", opts.RouteTag)
	if opts.HTTPDo != nil {
		client.httpDo = opts.HTTPDo
	}

	var (
		botSpamTicket   string
		ticketExpireSec int64
	)

	if opts.OtherOwner {
		acctOrigin := strings.TrimRight(strings.TrimSpace(opts.AcctwebOrigin), "/")
		if acctOrigin == "" {
			acctOrigin = DefaultAcctwebOrigin
		}
		ticket, err := runRealNameAuth(ctx, client, acctOrigin, opts.RouteTag, timeout, pollInterval, out)
		if err != nil {
			return nil, err
		}
		botSpamTicket = ticket.botSpamTicket
		ticketExpireSec = ticket.expireTimeSec
	}

	qrResp, err := client.FetchQRCode(ctx, botType, opts.LocalTokens, botSpamTicket)
	if err != nil {
		return nil, fmt.Errorf("fetch WeChat QR code: %w", err)
	}

	_, _ = fmt.Fprintln(out, "Scan this QR code with WeChat to bind Clapbot:")
	displayQRCode(out, qrResp.QRCodeImgContent)

	deadline := time.Now().Add(timeout)
	currentBase := baseURL
	currentQR := qrResp.QRCode
	pendingVerifyCode := ""
	scannedPrinted := false
	refreshCount := 1

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		statusResp, err := client.PollQRStatus(ctx, currentBase, currentQR, pendingVerifyCode)
		if err != nil {
			return nil, err
		}

		if strings.Contains(statusResp.Status, "need_verifycode") {
			if pendingVerifyCode != "" {
				_, _ = fmt.Fprint(out, "Incorrect PIN. Enter the digits shown in WeChat: ")
			} else {
				_, _ = fmt.Fprint(out, "Enter the verification digits shown in WeChat: ")
			}
			line, readErr := reader.ReadString('\n')
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				return nil, fmt.Errorf("read verification code: %w", readErr)
			}
			pendingVerifyCode = strings.TrimSpace(line)
			continue
		}

		switch statusResp.Status {
		case "wait":
			// Continue polling.

		case "scaned":
			if pendingVerifyCode != "" {
				pendingVerifyCode = ""
			}
			if !scannedPrinted {
				_, _ = fmt.Fprintln(out, "QR code scanned — please confirm login on your phone...")
				scannedPrinted = true
			}

		case "scaned_but_redirect":
			if host := strings.TrimSpace(statusResp.RedirectHost); host != "" {
				if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
					currentBase = strings.TrimRight(host, "/")
				} else {
					currentBase = "https://" + host
				}
			}

		case "expired", "verify_code_blocked":
			pendingVerifyCode = ""
			refreshCount++
			if refreshCount > maxQRRefreshCount {
				msg := "QR code expired too many times; please try again."
				if statusResp.Status == "verify_code_blocked" {
					msg = "Too many invalid verification codes; please try again."
				}
				return &QRLoginResult{Connected: false, Message: msg}, errors.New(msg)
			}
			if botSpamTicket != "" && ticketExpireSec-time.Now().Unix() <= ticketRefreshMarginSec {
				msg := "Real-name authorization ticket is about to expire; please restart login."
				return &QRLoginResult{Connected: false, Message: msg}, errors.New(msg)
			}
			_, _ = fmt.Fprintf(out, "\nRefreshing QR code (%d/%d)...\n", refreshCount, maxQRRefreshCount)
			nextQR, err := client.FetchQRCode(ctx, botType, opts.LocalTokens, botSpamTicket)
			if err != nil {
				return nil, fmt.Errorf("refresh QR code: %w", err)
			}
			currentQR = nextQR.QRCode
			currentBase = baseURL
			scannedPrinted = false
			displayQRCode(out, nextQR.QRCodeImgContent)

		case "binded_redirect":
			msg := "This WeChat bot is already bound."
			_, _ = fmt.Fprintln(out, msg)
			return &QRLoginResult{
				Connected:        false,
				AlreadyConnected: true,
				Message:          msg,
			}, nil

		case "confirmed":
			if strings.TrimSpace(statusResp.ILinkBotID) == "" {
				return nil, errors.New("login confirmed but server did not return ilink_bot_id")
			}
			if strings.TrimSpace(statusResp.BotToken) == "" {
				return nil, errors.New("login confirmed but server did not return bot_token")
			}
			effectiveBase := strings.TrimRight(strings.TrimSpace(statusResp.BaseURL), "/")
			if effectiveBase == "" {
				effectiveBase = currentBase
			}
			return &QRLoginResult{
				Connected: true,
				BotToken:  strings.TrimSpace(statusResp.BotToken),
				AccountID: strings.TrimSpace(statusResp.ILinkBotID),
				BaseURL:   effectiveBase,
				UserID:    strings.TrimSpace(statusResp.ILinkUserID),
				Message:   "Successfully connected Clapbot to WeChat.",
			}, nil
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}

	return &QRLoginResult{
		Connected: false,
		Message:   "WeChat QR login timed out; please retry.",
	}, errors.New("WeChat QR login timed out")
}

type realNameTicket struct {
	botSpamTicket string
	authURL       string
	expireTimeSec int64
}

func runRealNameAuth(
	ctx context.Context,
	client *Client,
	origin string,
	routeTag string,
	timeout time.Duration,
	pollInterval time.Duration,
	out io.Writer,
) (*realNameTicket, error) {
	ticket, err := fetchRealNameTicket(ctx, client, origin, routeTag)
	if err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintln(out, "Other-owner bind: scan this real-name authorization QR code with your own WeChat (requires WeChat Pay real-name verification):")
	displayQRCode(out, ticket.authURL)

	deadline := time.Now().Add(timeout)
	expTime := time.Unix(ticket.expireTimeSec, 0)
	if expTime.Before(deadline) {
		deadline = expTime
	}

	refreshed := false
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		status, err := queryRealNameAuthStatus(ctx, client, origin, routeTag, ticket.botSpamTicket)
		if err != nil {
			// Match openclaw-weixin: transient query failure treated as pending (0).
			status = 0
		}
		switch status {
		case 0:
			// pending
		case 1:
			_, _ = fmt.Fprintln(out, "Real-name authorization approved.")
			return ticket, nil
		case 2:
			return nil, errors.New("real-name authorization was not approved")
		case 3:
			if refreshed {
				return nil, errors.New("real-name bind ticket invalid; please restart login")
			}
			refreshed = true
			ticket, err = fetchRealNameTicket(ctx, client, origin, routeTag)
			if err != nil {
				return nil, fmt.Errorf("refresh real-name ticket: %w", err)
			}
			_, _ = fmt.Fprintln(out, "Real-name QR refreshed; please scan again:")
			displayQRCode(out, ticket.authURL)
			expTime = time.Unix(ticket.expireTimeSec, 0)
			if expTime.Before(deadline) {
				deadline = expTime
			}
		default:
			return nil, fmt.Errorf("unexpected real-name auth_status=%d", status)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
	return nil, errors.New("real-name authorization timed out")
}

func fetchRealNameTicket(ctx context.Context, client *Client, origin, routeTag string) (*realNameTicket, error) {
	u, err := url.Parse(strings.TrimRight(origin, "/") + AcctwebCGIPath)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("step", "get_auth_url")
	q.Set("plugin_version", channelVersion)
	if cradle := cradleHostname(routeTag); cradle != "" {
		q.Set("_cradle_hostname", cradle)
	}
	u.RawQuery = q.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, acctwebTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.doRequest(reqCtx, req)
	if err != nil {
		return nil, fmt.Errorf("get_auth_url: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("get_auth_url HTTP %d", resp.StatusCode)
	}

	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, fmt.Errorf("get_auth_url invalid JSON: %w", err)
	}
	body := top
	if dataMap, ok := top["data"].(map[string]any); ok {
		body = dataMap
	}
	ticketStr, _ := body["bot_spam_ticket"].(string)
	authURL, _ := body["auth_url"].(string)
	expSec, ok := parseInt64Any(body["expire_time"])
	if !hexTicketRE.MatchString(ticketStr) || strings.TrimSpace(authURL) == "" || !ok || expSec <= time.Now().Unix() {
		return nil, errors.New("get_auth_url returned invalid bind ticket fields")
	}
	return &realNameTicket{
		botSpamTicket: ticketStr,
		authURL:       authURL,
		expireTimeSec: expSec,
	}, nil
}

func queryRealNameAuthStatus(ctx context.Context, client *Client, origin, routeTag, ticket string) (int, error) {
	u, err := url.Parse(strings.TrimRight(origin, "/") + AcctwebCGIPath)
	if err != nil {
		return 0, err
	}
	q := u.Query()
	q.Set("step", "query_auth_result")
	q.Set("bot_spam_ticket", ticket)
	if cradle := cradleHostname(routeTag); cradle != "" {
		q.Set("_cradle_hostname", cradle)
	}
	u.RawQuery = q.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, acctwebTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.doRequest(reqCtx, req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("query_auth_result HTTP %d", resp.StatusCode)
	}
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil {
		return 0, err
	}
	body := top
	if dataMap, ok := top["data"].(map[string]any); ok {
		body = dataMap
	}
	st, ok := parseInt64Any(body["auth_status"])
	if !ok {
		return 0, errors.New("missing auth_status")
	}
	return int(st), nil
}

func parseInt64Any(v any) (int64, bool) {
	switch val := v.(type) {
	case float64:
		return int64(val), true
	case int64:
		return val, true
	case int:
		return int64(val), true
	case json.Number:
		n, err := val.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}
