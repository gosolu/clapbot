package wechat

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gosolu/httpr"
)

const (
	defaultLongPollTimeout = 35 * time.Second
	defaultAPITimeout      = 15 * time.Second
	defaultConfigTimeout   = 10 * time.Second
	qrLongPollTimeout      = 35 * time.Second
)

// Client talks to the WeChat iLink Bot HTTPS JSON API.
type Client struct {
	baseURL  string
	token    string
	routeTag string
	httpDo   func(ctx context.Context, req *http.Request) (*http.Response, error)
}

// NewClient constructs a WeChat iLink Bot API client.
func NewClient(baseURL, token, routeTag string) *Client {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	return &Client{
		baseURL:  base,
		token:    strings.TrimSpace(token),
		routeTag: strings.TrimSpace(routeTag),
		httpDo:   httpr.Do,
	}
}

func (c *Client) doRequest(ctx context.Context, req *http.Request) (*http.Response, error) {
	if c.httpDo != nil {
		return c.httpDo(ctx, req)
	}
	return httpr.Do(ctx, req)
}

// cradleHostname converts a routeTag (e.g. "10086") into "g10086".
func cradleHostname(routeTag string) string {
	v := strings.TrimSpace(routeTag)
	if v == "" {
		return ""
	}
	if strings.HasPrefix(v, "g") {
		return v
	}
	return "g" + v
}

func appendCradleHostname(rawURL, routeTag string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if cradle := cradleHostname(routeTag); cradle != "" {
		q := u.Query()
		q.Set("_cradle_hostname", cradle)
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

func (c *Client) buildURL(baseOverride, endpoint string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseOverride), "/")
	if base == "" {
		base = c.baseURL
	}
	ep := strings.TrimLeft(endpoint, "/")
	return appendCradleHostname(base+"/"+ep, c.routeTag)
}

func randomWechatUIN() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	v := binary.BigEndian.Uint32(b[:])
	return base64.StdEncoding.EncodeToString([]byte(strconv.FormatUint(uint64(v), 10)))
}

func (c *Client) setCommonHeaders(h http.Header) {
	h.Set("iLink-App-Id", ilinkAppID)
	h.Set("iLink-App-ClientVersion", strconv.Itoa(ilinkClientVersion))
	if c.routeTag != "" {
		h.Set("SKRouteTag", c.routeTag)
	}
}

func (c *Client) setPostHeaders(h http.Header, includeAuth bool) {
	c.setCommonHeaders(h)
	h.Set("Content-Type", "application/json")
	h.Set("AuthorizationType", "ilink_bot_token")
	h.Set("X-WECHAT-UIN", randomWechatUIN())
	if includeAuth && c.token != "" {
		h.Set("Authorization", "Bearer "+c.token)
	}
}

func (c *Client) postJSON(
	ctx context.Context,
	baseOverride string,
	endpoint string,
	payload any,
	includeAuth bool,
	timeout time.Duration,
) ([]byte, error) {
	targetURL, err := c.buildURL(baseOverride, endpoint)
	if err != nil {
		return nil, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal %s: %w", endpoint, err)
	}

	reqCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	c.setPostHeaders(req.Header, includeAuth)

	resp, err := c.doRequest(reqCtx, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("wechat POST %s HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func (c *Client) getRaw(
	ctx context.Context,
	baseOverride string,
	endpoint string,
	timeout time.Duration,
) ([]byte, error) {
	targetURL, err := c.buildURL(baseOverride, endpoint)
	if err != nil {
		return nil, err
	}

	reqCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	c.setCommonHeaders(req.Header)

	resp, err := c.doRequest(reqCtx, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("wechat GET %s HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

// GetUpdates long-polls POST /ilink/bot/getupdates.
// A client-side long-poll timeout returns an empty successful response so the loop can retry cleanly,
// while cancellation of the parent ctx is returned as ctx.Err().
func (c *Client) GetUpdates(ctx context.Context, getUpdatesBuf string, timeout time.Duration) (*GetUpdatesResp, error) {
	if timeout <= 0 {
		timeout = defaultLongPollTimeout
	}
	raw, err := c.postJSON(ctx, "", "ilink/bot/getupdates", GetUpdatesReq{
		GetUpdatesBuf: getUpdatesBuf,
		BaseInfo:      buildBaseInfo(),
	}, true, timeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return &GetUpdatesResp{Ret: 0, GetUpdatesBuf: getUpdatesBuf}, nil
		}
		return nil, err
	}
	var resp GetUpdatesResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode getUpdates: %w", err)
	}
	return &resp, nil
}

// SendMessage sends a single WeixinMessage via POST /ilink/bot/sendmessage.
func (c *Client) SendMessage(ctx context.Context, msg *WeixinMessage) (*SendMessageResp, error) {
	raw, err := c.postJSON(ctx, "", "ilink/bot/sendmessage", SendMessageReq{
		Msg:      msg,
		BaseInfo: buildBaseInfo(),
	}, true, defaultAPITimeout)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return &SendMessageResp{}, nil
	}
	var resp SendMessageResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode sendMessage: %w", err)
	}
	if resp.Ret != 0 {
		return nil, fmt.Errorf("wechat sendMessage ret=%d errmsg=%s", resp.Ret, resp.ErrMsg)
	}
	return &resp, nil
}

// GetUploadURL requests a pre-signed CDN upload URL/param via POST /ilink/bot/getuploadurl.
func (c *Client) GetUploadURL(ctx context.Context, req GetUploadURLReq) (*GetUploadURLResp, error) {
	req.BaseInfo = buildBaseInfo()
	raw, err := c.postJSON(ctx, "", "ilink/bot/getuploadurl", req, true, defaultAPITimeout)
	if err != nil {
		return nil, err
	}
	var resp GetUploadURLResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode getUploadUrl: %w", err)
	}
	return &resp, nil
}

// GetConfig fetches per-user bot config (including typing_ticket) via POST /ilink/bot/getconfig.
func (c *Client) GetConfig(ctx context.Context, userID, contextToken string) (*GetConfigResp, error) {
	raw, err := c.postJSON(ctx, "", "ilink/bot/getconfig", GetConfigReq{
		ILinkUserID:  userID,
		ContextToken: contextToken,
		BaseInfo:     buildBaseInfo(),
	}, true, defaultConfigTimeout)
	if err != nil {
		return nil, err
	}
	var resp GetConfigResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode getConfig: %w", err)
	}
	return &resp, nil
}

// SendTyping sets (status=1) or cancels (status=2) the typing indicator via POST /ilink/bot/sendtyping.
func (c *Client) SendTyping(ctx context.Context, userID, typingTicket string, status int) error {
	_, err := c.postJSON(ctx, "", "ilink/bot/sendtyping", SendTypingReq{
		ILinkUserID:  userID,
		TypingTicket: typingTicket,
		Status:       status,
		BaseInfo:     buildBaseInfo(),
	}, true, defaultConfigTimeout)
	return err
}

// NotifyStart notifies the backend that the channel client has started.
func (c *Client) NotifyStart(ctx context.Context) (*NotifyResp, error) {
	raw, err := c.postJSON(ctx, "", "ilink/bot/msg/notifystart", NotifyReq{
		BaseInfo: buildBaseInfo(),
	}, true, defaultConfigTimeout)
	if err != nil {
		return nil, err
	}
	var resp NotifyResp
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("decode notifyStart: %w", err)
		}
	}
	return &resp, nil
}

// NotifyStop notifies the backend that the channel client is stopping.
func (c *Client) NotifyStop(ctx context.Context) (*NotifyResp, error) {
	raw, err := c.postJSON(ctx, "", "ilink/bot/msg/notifystop", NotifyReq{
		BaseInfo: buildBaseInfo(),
	}, true, defaultConfigTimeout)
	if err != nil {
		return nil, err
	}
	var resp NotifyResp
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("decode notifyStop: %w", err)
		}
	}
	return &resp, nil
}

// FetchQRCode requests a new bot bind QR code via POST /ilink/bot/get_bot_qrcode.
func (c *Client) FetchQRCode(ctx context.Context, botType string, localTokens []string, botSpamTicket string) (*QRCodeResp, error) {
	if botType == "" {
		botType = DefaultBotType
	}
	if localTokens == nil {
		localTokens = []string{}
	}
	payload := map[string]any{
		"local_token_list": localTokens,
	}
	if botSpamTicket != "" {
		payload["bot_spam_ticket"] = botSpamTicket
	}
	endpoint := "ilink/bot/get_bot_qrcode?bot_type=" + url.QueryEscape(botType)
	raw, err := c.postJSON(ctx, "", endpoint, payload, false, defaultAPITimeout)
	if err != nil {
		return nil, err
	}
	var resp QRCodeResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode get_bot_qrcode: %w", err)
	}
	if resp.QRCode == "" || resp.QRCodeImgContent == "" {
		return nil, fmt.Errorf("get_bot_qrcode returned empty qrcode fields")
	}
	return &resp, nil
}

// PollQRStatus long-polls GET /ilink/bot/get_qrcode_status.
// Client-side timeouts and transient network/HTTP errors map to status="wait" unless parent ctx is canceled.
func (c *Client) PollQRStatus(ctx context.Context, baseOverride, qrcode, verifyCode string) (*QRStatusResp, error) {
	endpoint := "ilink/bot/get_qrcode_status?qrcode=" + url.QueryEscape(qrcode)
	if verifyCode != "" {
		endpoint += "&verify_code=" + url.QueryEscape(verifyCode)
	}
	raw, err := c.getRaw(ctx, baseOverride, endpoint, qrLongPollTimeout)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Match openclaw-weixin: timeout or transient gateway error maps to "wait".
		return &QRStatusResp{Status: "wait"}, nil
	}
	var resp QRStatusResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return &QRStatusResp{Status: "wait"}, nil
	}
	if resp.Status == "" {
		resp.Status = "wait"
	}
	return &resp, nil
}
