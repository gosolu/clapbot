package wechat

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunQRLoginFlowWithRedirectPinAndRefresh(t *testing.T) {
	var qrCalls atomic.Int32
	var pollStep atomic.Int32
	var receivedVerifyCode string

	// Secondary server to verify scaned_but_redirect host switching.
	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ilink/bot/get_qrcode_status" {
			http.NotFound(w, r)
			return
		}
		vc := r.URL.Query().Get("verify_code")
		if vc == "" {
			_ = json.NewEncoder(w).Encode(QRStatusResp{Status: "need_verifycode"})
			return
		}
		receivedVerifyCode = vc
		_ = json.NewEncoder(w).Encode(QRStatusResp{
			Status:      "confirmed",
			BotToken:    "wx_bot_token_123",
			ILinkBotID:  "bot_001@im.wechat",
			BaseURL:     "https://ilinkai.weixin.qq.com",
			ILinkUserID: "owner_wx_99",
		})
	}))
	defer redirectSrv.Close()

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/get_bot_qrcode":
			if r.URL.Query().Get("bot_type") != "3" {
				http.Error(w, "bad bot_type", http.StatusBadRequest)
				return
			}
			n := qrCalls.Add(1)
			_ = json.NewEncoder(w).Encode(QRCodeResp{
				QRCode:           "qr_" + string(rune('0'+n)),
				QRCodeImgContent: "https://liteapp.weixin.qq.com/q/" + string(rune('0'+n)),
			})
		case "/ilink/bot/get_qrcode_status":
			step := pollStep.Add(1)
			switch step {
			case 1:
				_ = json.NewEncoder(w).Encode(QRStatusResp{Status: "wait"})
			case 2:
				// Force a QR refresh once.
				_ = json.NewEncoder(w).Encode(QRStatusResp{Status: "expired"})
			case 3:
				_ = json.NewEncoder(w).Encode(QRStatusResp{
					Status:       "scaned_but_redirect",
					RedirectHost: redirectSrv.URL,
				})
			default:
				_ = json.NewEncoder(w).Encode(QRStatusResp{Status: "wait"})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer primarySrv.Close()

	var out bytes.Buffer
	res, err := RunQRLogin(context.Background(), QRLoginOptions{
		BaseURL:      primarySrv.URL,
		Timeout:      10 * time.Second,
		PollInterval: 5 * time.Millisecond,
		Out:          &out,
		In:           strings.NewReader("482910\n"),
		HTTPDo: func(_ context.Context, req *http.Request) (*http.Response, error) {
			return http.DefaultClient.Do(req)
		},
	})
	if err != nil {
		t.Fatalf("RunQRLogin: %v", err)
	}
	if !res.Connected {
		t.Fatalf("expected Connected=true, got %+v", res)
	}
	if res.BotToken != "wx_bot_token_123" || res.AccountID != "bot_001@im.wechat" || res.UserID != "owner_wx_99" {
		t.Fatalf("unexpected login result: %+v", res)
	}
	if receivedVerifyCode != "482910" {
		t.Fatalf("expected verify_code=482910, got %q", receivedVerifyCode)
	}
	if qrCalls.Load() != 2 {
		t.Fatalf("expected 2 QR fetches (initial + refresh), got %d", qrCalls.Load())
	}
	if !strings.Contains(out.String(), "https://liteapp.weixin.qq.com/q/1") {
		t.Fatalf("expected fallback URL in output")
	}
}

func TestRunQRLoginBindedRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/get_bot_qrcode":
			_ = json.NewEncoder(w).Encode(QRCodeResp{
				QRCode:           "qr_bound",
				QRCodeImgContent: "https://example.com/qr",
			})
		case "/ilink/bot/get_qrcode_status":
			_ = json.NewEncoder(w).Encode(QRStatusResp{Status: "binded_redirect"})
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	res, err := RunQRLogin(context.Background(), QRLoginOptions{
		BaseURL:      srv.URL,
		Timeout:      5 * time.Second,
		PollInterval: 5 * time.Millisecond,
		Out:          &out,
		HTTPDo: func(_ context.Context, req *http.Request) (*http.Response, error) {
			return srv.Client().Do(req)
		},
	})
	if err != nil {
		t.Fatalf("RunQRLogin binded_redirect: %v", err)
	}
	if !res.AlreadyConnected {
		t.Fatalf("expected AlreadyConnected=true, got %+v", res)
	}
}
