package proxy

// imagesize.go — a request body's size for token estimates, with each image
// priced by its pixels instead of its base64.
//
// The KV-admission ask (kvAsk) and the reasoning budget size a prompt from
// its body bytes. Text bytes say roughly how many tokens a prompt is; a
// base64 image's bytes do not: a 1 MB screenshot is ~1.3M characters, which
// at 3.3 bytes a token would ask for ~400k tokens of KV (capped at the
// context window), while a Qwen-VL backend spends about 1,300 tokens on it.
// So each image's base64 is replaced, in the size, by its token estimate in
// bytes (estBodyBytes), and text keeps its current estimate.
//
// Images are sized from their header only (image.DecodeConfig for png, jpeg
// and gif; the first chunk for webp): no pixels are decoded, and only the
// base64 the header needs is. The formula is the local vision backends' (the
// only ones KV admission and the reasoning budget run for): Qwen3-VL and
// Qwen4, 32-pixel patches (16 px merged 2x2) after scaling into
// [qwenMinPixels, qwenMaxPixels], plus the vision start/end markers.
// Measured on Qwen4-35B-A3B (basalt) 2026-12-15: 448x448 198 tokens,
// 1024x768 770, 1920x1080 2042, exactly this formula. (Qwen2.5-VL's 28 px
// patches would overcount these by ~30%.) An image that cannot be sized (an http URL, an unreadable header)
// counts as the largest image (qwenMaxImageTokens): an estimate that is too
// low admits a request the pool cannot hold.
//
// agentkit's llm.PartTokens (v0.51) prices parts the same way for every
// provider; swap to it once corrallm is on that release.

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	_ "image/gif"  // register for image.DecodeConfig
	_ "image/jpeg" // ditto
	_ "image/png"  // ditto
	"io"
	"math"
	"strings"
)

const (
	qwenPatch          = 32              // 16 px patches merged 2x2
	qwenMinPixels      = 4 * 32 * 32     // min_pixels: 4 patches
	qwenMaxPixels      = 16384 * 32 * 32 // max_pixels: 16,384 patches
	qwenMarkers        = 2               // <|vision_start|> <|vision_end|>
	qwenMaxImageTokens = 16384 + qwenMarkers
)

// estBodyBytes is len(body) with every image's payload replaced by its
// token estimate in bytes at bytesPerToken. A body with no image is
// len(body), unparsed.
func estBodyBytes(body []byte, bytesPerToken float64) int {
	if !bytes.Contains(body, []byte(`data:image/`)) && !bytes.Contains(body, []byte(`image_url`)) &&
		!bytes.Contains(body, []byte(`"image/`)) {
		return len(body)
	}
	var v any
	if json.Unmarshal(body, &v) != nil {
		return len(body)
	}
	payload, tokens := imagesIn(v)
	if payload == 0 && tokens == 0 {
		return len(body)
	}
	n := len(body) - payload + int(math.Ceil(float64(tokens)*bytesPerToken))
	return max(n, 0)
}

// imagesIn walks a decoded body for images: the bytes of their payloads in
// the body, and their token estimate.
//   - OpenAI chat: {"type":"image_url","image_url":{"url":"data:image/…;base64,…" | "https://…"}}
//   - Anthropic:   {"type":"image","source":{"type":"base64","media_type":"image/…","data":"…"}}
//   - any other string that is a data:image/ URI.
func imagesIn(v any) (payload, tokens int) {
	switch x := v.(type) {
	case map[string]any:
		if src, ok := x["source"].(map[string]any); ok && x["type"] == "image" {
			if d, ok := src["data"].(string); ok && src["type"] == "base64" {
				w, h, ok := imageSize(base64.NewDecoder(base64.StdEncoding, strings.NewReader(d)))
				return len(d), qwenImageTokens(w, h, ok)
			}
			if src["type"] == "url" {
				return 0, qwenMaxImageTokens
			}
		}
		if iu, ok := x["image_url"]; ok && x["type"] == "image_url" {
			u, _ := iu.(string)
			if m, ok := iu.(map[string]any); ok {
				u, _ = m["url"].(string)
			}
			if strings.HasPrefix(u, "data:") {
				w, h, ok := dataURISize(u)
				return len(u), qwenImageTokens(w, h, ok)
			}
			return 0, qwenMaxImageTokens // a URL the backend fetches
		}
		for _, e := range x {
			p, t := imagesIn(e)
			payload, tokens = payload+p, tokens+t
		}
	case []any:
		for _, e := range x {
			p, t := imagesIn(e)
			payload, tokens = payload+p, tokens+t
		}
	case string:
		if strings.HasPrefix(x, "data:image/") {
			w, h, ok := dataURISize(x)
			return len(x), qwenImageTokens(w, h, ok)
		}
	}
	return payload, tokens
}

// qwenImageTokens is a w x h image's tokens on a Qwen-VL backend; the
// largest image's when the size is unknown.
func qwenImageTokens(w, h int, ok bool) int {
	if !ok || w <= 0 || h <= 0 {
		return qwenMaxImageTokens
	}
	fw, fh := float64(w), float64(h)
	if px := fw * fh; px > qwenMaxPixels {
		s := math.Sqrt(qwenMaxPixels / px)
		fw, fh = fw*s, fh*s
	} else if px < qwenMinPixels {
		s := math.Sqrt(qwenMinPixels / px)
		fw, fh = fw*s, fh*s
	}
	pw := max(1, int(math.Round(fw/qwenPatch)))
	ph := max(1, int(math.Round(fh/qwenPatch)))
	return min(pw*ph, qwenMaxImageTokens-qwenMarkers) + qwenMarkers
}

// dataURISize reads a base64 data: URI image's size from its header.
func dataURISize(uri string) (int, int, bool) {
	meta, data, ok := strings.Cut(strings.TrimPrefix(uri, "data:"), ",")
	if !ok || !strings.HasSuffix(meta, ";base64") {
		return 0, 0, false
	}
	return imageSize(base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)))
}

// imageSize reads an image's pixel size from its header without decoding its
// pixels: png, jpeg and gif through image.DecodeConfig, webp from its first
// chunk. ok is false for anything else.
func imageSize(r io.Reader) (w, h int, ok bool) {
	br := bufio.NewReader(r)
	if head, _ := br.Peek(30); len(head) >= 30 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WEBP" {
		w, h := webpSize(head)
		return w, h, w > 0 && h > 0
	}
	c, _, err := image.DecodeConfig(br)
	if err != nil || c.Width <= 0 || c.Height <= 0 {
		return 0, 0, false
	}
	return c.Width, c.Height, true
}

// webpSize parses a WebP's first chunk: VP8X, VP8L or "VP8 ".
func webpSize(b []byte) (int, int) {
	u24 := func(p []byte) int { return int(p[0]) | int(p[1])<<8 | int(p[2])<<16 }
	switch string(b[12:16]) {
	case "VP8X":
		return 1 + u24(b[24:27]), 1 + u24(b[27:30])
	case "VP8L":
		if b[20] != 0x2f {
			return 0, 0
		}
		v := binary.LittleEndian.Uint32(b[21:25])
		return 1 + int(v&0x3FFF), 1 + int((v>>14)&0x3FFF)
	case "VP8 ":
		return int(binary.LittleEndian.Uint16(b[26:28]) & 0x3FFF), int(binary.LittleEndian.Uint16(b[28:30]) & 0x3FFF)
	}
	return 0, 0
}
