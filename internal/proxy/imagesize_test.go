package proxy

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iodesystems/corrallm/internal/config"
)

// pngOf is a w x h PNG; noise makes its payload large, as a photo's is.
func pngOf(t *testing.T, w, h int, noise bool) string {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	if noise {
		rand.New(rand.NewSource(1)).Read(img.Pix)
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

func chatWithImage(text, url string) []byte {
	return []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"` + text +
		`"},{"type":"image_url","image_url":{"url":"` + url + `"}}]}]}`)
}

func TestQwenImageTokens(t *testing.T) {
	// Measured on Qwen4-35B-A3B: 32 px patches plus the two markers.
	for _, c := range []struct{ w, h, want int }{{448, 448, 198}, {1024, 768, 770}, {1920, 1080, 2042}} {
		if got := qwenImageTokens(c.w, c.h, true); got != c.want {
			t.Errorf("%dx%d = %d, want the measured %d", c.w, c.h, got, c.want)
		}
	}
	// Over max_pixels: scaled to fit, never past the cap.
	if got := qwenImageTokens(20000, 20000, true); got > qwenMaxImageTokens || got < 16000 {
		t.Errorf("20000x20000 = %d, want about the %d cap", got, qwenMaxImageTokens)
	}
	// Tiny: scaled up to min_pixels.
	if got := qwenImageTokens(10, 10, true); got != 4+2 {
		t.Errorf("10x10 = %d, want min_pixels' 4 + 2", got)
	}
	if got := qwenImageTokens(0, 0, false); got != qwenMaxImageTokens {
		t.Errorf("unsized = %d, want the largest image", got)
	}
}

// An image costs its pixels, whatever its base64 weighs.
func TestEstBodyBytesPricesImagesByPixels(t *testing.T) {
	plain := pngOf(t, 1024, 768, false)
	heavy := pngOf(t, 1024, 768, true) // same size, ~3 MB of base64
	if len(heavy) < 100*len(plain) {
		t.Fatalf("test images too alike: %d vs %d bytes", len(heavy), len(plain))
	}
	a := estBodyBytes(chatWithImage("look", "data:image/png;base64,"+plain), kvBytesPerToken)
	b := estBodyBytes(chatWithImage("look", "data:image/png;base64,"+heavy), kvBytesPerToken)
	if a != b {
		t.Errorf("same pixels, %d vs %d estimated bytes: the base64 length leaked in", a, b)
	}
	want := kvTokens(b)
	img := qwenImageTokens(1024, 768, true)
	if want < img || want > img+100 {
		t.Errorf("1024x768 body = %d tokens, want about the image's %d", want, img)
	}
	// Raw length would have asked ~1M tokens.
	if raw := kvTokens(len(chatWithImage("look", "data:image/png;base64,"+heavy))); raw < 100*want {
		t.Errorf("raw %d vs priced %d: the fix should matter", raw, want)
	}
}

func TestEstBodyBytesShapes(t *testing.T) {
	px := pngOf(t, 640, 320, false) // 20 x 10 patches
	tok := qwenImageTokens(640, 320, true)
	anth := []byte(`{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + px + `"}}]}]}`)
	if got := kvTokens(estBodyBytes(anth, kvBytesPerToken)); got < tok || got > tok+60 {
		t.Errorf("Anthropic image = %d tokens, want about %d", got, tok)
	}
	url := chatWithImage("x", "https://example.com/a.png")
	if got := kvTokens(estBodyBytes(url, kvBytesPerToken)); got < qwenMaxImageTokens {
		t.Errorf("an image by URL = %d tokens, want at least the largest image's %d", got, qwenMaxImageTokens)
	}
	text := []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("y", 5000) + `"}]}`)
	if got := estBodyBytes(text, kvBytesPerToken); got != len(text) {
		t.Errorf("text only = %d, want its length %d", got, len(text))
	}
	if got := estBodyBytes([]byte(`not json image_url`), kvBytesPerToken); got != 18 {
		t.Errorf("unparseable = %d, want its length", got)
	}
}

func TestKVAskPricesAnImageByItsPixels(t *testing.T) {
	p := &Proxy{}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	m := config.Model{KVPool: &config.KVPool{Tokens: 188416}}
	body := chatWithImage("describe", "data:image/png;base64,"+pngOf(t, 1024, 768, true))
	a := p.kvAsk(r, m, body)
	img := qwenImageTokens(1024, 768, true)
	if prompt := a.Tokens - config.DefaultKVReserveTokens; prompt < img || prompt > img+100 {
		t.Errorf("ask %d (prompt %d), want the image's ~%d tokens plus the reserve", a.Tokens, prompt, img)
	}
	if a.Account.BodyBytes != len(body) {
		t.Errorf("BodyBytes = %d, want the raw size %d (telemetry)", a.Account.BodyBytes, len(body))
	}
}
