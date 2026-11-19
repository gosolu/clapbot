package wechat

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestAESECBRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef")
	cases := [][]byte{
		{},
		[]byte("a"),
		[]byte("15 bytes plain!"),
		[]byte("16 bytes exact!!"),
		bytes.Repeat([]byte("hello wechat cdn "), 50),
	}

	for _, plain := range cases {
		ct, err := encryptAESECB(plain, key)
		if err != nil {
			t.Fatalf("encryptAESECB(len=%d): %v", len(plain), err)
		}
		if want := aesECBPaddedSize(len(plain)); len(ct) != want {
			t.Fatalf("ciphertext len=%d, want %d (plain len=%d)", len(ct), want, len(plain))
		}
		got, err := decryptAESECB(ct, key)
		if err != nil {
			t.Fatalf("decryptAESECB(len=%d): %v", len(plain), err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("roundtrip mismatch for len=%d", len(plain))
		}
	}
}

func TestParseAESKeyFormats(t *testing.T) {
	rawKey := []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x10, 0x32, 0x54, 0x76, 0x98, 0xba, 0xdc, 0xfe}
	hexKey := hex.EncodeToString(rawKey)

	// Format 1: base64(raw 16 bytes)
	b64Raw := base64.StdEncoding.EncodeToString(rawKey)
	got1, err := parseAESKey(b64Raw)
	if err != nil {
		t.Fatalf("parseAESKey(raw): %v", err)
	}
	if !bytes.Equal(got1, rawKey) {
		t.Fatalf("raw key mismatch: %x vs %x", got1, rawKey)
	}

	// Format 2: base64(32-char hex string)
	b64Hex := base64.StdEncoding.EncodeToString([]byte(hexKey))
	got2, err := parseAESKey(b64Hex)
	if err != nil {
		t.Fatalf("parseAESKey(hex): %v", err)
	}
	if !bytes.Equal(got2, rawKey) {
		t.Fatalf("hex key mismatch: %x vs %x", got2, rawKey)
	}

	// Invalid key length
	if _, err := parseAESKey(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Fatalf("expected error for invalid key length")
	}
}

func TestCDNUploadAndDownloadRoundTrip(t *testing.T) {
	var storedCiphertext []byte
	var uploadAttempts atomic.Int32
	var gotUploadReq GetUploadURLReq

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getuploadurl":
			if err := json.NewDecoder(r.Body).Decode(&gotUploadReq); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(GetUploadURLResp{
				UploadFullURL: srv.URL + "/cdn/upload-direct",
			})
		case "/cdn/upload-direct":
			attempt := uploadAttempts.Add(1)
			// Fail first attempt with 500 to verify retry behavior.
			if attempt == 1 {
				http.Error(w, "transient error", http.StatusInternalServerError)
				return
			}
			storedCiphertext, _ = io.ReadAll(r.Body)
			w.Header().Set("x-encrypted-param", "enc_param_xyz")
			w.WriteHeader(http.StatusOK)
		case "/c2c/download":
			if r.URL.Query().Get("encrypted_query_param") != "enc_param_xyz" {
				http.Error(w, "bad param", http.StatusBadRequest)
				return
			}
			_, _ = w.Write(storedCiphertext)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "test-token", "")
	client.httpDo = func(_ context.Context, req *http.Request) (*http.Response, error) {
		return srv.Client().Do(req)
	}

	plaintext := []byte("secret wechat attachment content 1234567890")
	info, err := uploadBytesToCDN(context.Background(), client, srv.URL+"/c2c", plaintext, "user_1", UploadMediaTypeFile)
	if err != nil {
		t.Fatalf("uploadBytesToCDN: %v", err)
	}
	if uploadAttempts.Load() != 2 {
		t.Fatalf("expected 2 upload attempts (1 retry), got %d", uploadAttempts.Load())
	}
	if info.DownloadEncryptedQueryParam != "enc_param_xyz" {
		t.Fatalf("unexpected download param: %q", info.DownloadEncryptedQueryParam)
	}
	if !gotUploadReq.NoNeedThumb || gotUploadReq.RawSize != len(plaintext) || gotUploadReq.FileSize != aesECBPaddedSize(len(plaintext)) {
		t.Fatalf("unexpected getUploadUrl payload: %+v", gotUploadReq)
	}

	// Download using fallback URL + CDNMediaRef (base64 of hex key).
	decrypted, err := downloadCDNMedia(context.Background(), client, srv.URL+"/c2c", info.CDNMediaRef(), "", defaultMaxMediaSize)
	if err != nil {
		t.Fatalf("downloadCDNMedia: %v", err)
	}
	if !bytes.Equal(decrypted, plaintext) {
		t.Fatalf("decrypted mismatch: got %q, want %q", decrypted, plaintext)
	}
}

func TestCDNUpload4xxAbortsImmediately(t *testing.T) {
	var attempts atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getuploadurl":
			_ = json.NewEncoder(w).Encode(GetUploadURLResp{
				UploadFullURL: srv.URL + "/cdn/upload",
			})
		case "/cdn/upload":
			attempts.Add(1)
			w.Header().Set("x-error-message", "forbidden")
			http.Error(w, "forbidden", http.StatusForbidden)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "tok", "")
	client.httpDo = func(_ context.Context, req *http.Request) (*http.Response, error) {
		return srv.Client().Do(req)
	}

	_, err := uploadBytesToCDN(context.Background(), client, srv.URL, []byte("abc"), "u1", UploadMediaTypeImage)
	if err == nil {
		t.Fatalf("expected error on 403")
	}
	if attempts.Load() != 1 {
		t.Fatalf("expected 1 attempt on 4xx, got %d", attempts.Load())
	}
}
