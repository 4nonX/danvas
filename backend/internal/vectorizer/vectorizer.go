// Package vectorizer redraws a raster image as an editable SVG on an
// operator-run image-to-SVG model (for example baidu/Unlimited-SVG served by
// vLLM). It is the server half of the Vectorize panel's "AI redraw" method:
// the browser renders the image exactly as it shows on the canvas, places it
// on the model's 2048 x 2048 input square, and sends it here; this package
// checks the image, streams the model's reply, and returns the SVG document.
//
// The endpoint is instance infrastructure, like object storage or OIDC: the
// operator runs the GPU server and points VECTORIZER_URL at it. There is no
// API key setting (AI keys are never read from the environment); keep the
// model server on a private network. When VECTORIZER_URL is unset the feature
// is off and the client does not offer it.
package vectorizer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // registers the JPEG decoder for DecodeConfig
	_ "image/png"  // registers the PNG decoder for DecodeConfig
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CanvasSize is the model's input square. The client pads the image onto it
// (white under transparency, grey around the image), the same preprocessing
// the reference inference scripts apply, so the model sees what it was
// trained on.
const CanvasSize = 2048

// Limits on what is accepted and returned.
const (
	// MaxImageBytes caps the decoded input image. A lossless 2048 x 2048 PNG
	// of busy artwork stays well under this; the client falls back to a
	// high-quality JPEG above it.
	MaxImageBytes = 12 << 20
	// MaxSVGBytes caps the streamed reply. The model's own output budget is
	// maxTokens; this guards against a server that ignores it.
	MaxSVGBytes = 4 << 20
	// maxTokens is the generation budget the reference client uses.
	maxTokens = 30000
	// prompt is the reference prompt: the image placeholder then "SVG:".
	prompt = "<image> SVG:"
)

// Temperatures for the two content kinds. The model's documentation
// suggests about 0 to 0.3 for CAD, diagrams and charts, and 0.5 to 0.8 for
// natural scenes and photos, where greedy decoding tends to loop.
const (
	TemperatureGraphic = 0.0
	TemperaturePhoto   = 0.6
)

// Errors callers map to user-facing messages.
var (
	ErrNotConfigured = errors.New("vectorizer: not configured")
	ErrBadImage      = errors.New("vectorizer: image must be a PNG or JPEG data URL of 2048 x 2048 pixels")
	ErrBusy          = errors.New("vectorizer: a redraw is already running for this user")
	ErrIncomplete    = errors.New("vectorizer: the model stopped before the drawing was complete")
	ErrTooLarge      = errors.New("vectorizer: the drawing is larger than the size limit")
	ErrInvalidSVG    = errors.New("vectorizer: the model's drawing is not a well-formed SVG")
	ErrTimeout       = errors.New("vectorizer: the model took too long")
	ErrUnavailable   = errors.New("vectorizer: the model server could not be reached")
)

// UpstreamError is a non-2xx reply from the model server.
type UpstreamError struct {
	Status int
	Body   string // first bytes of the reply, for the log only
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("vectorizer: model server answered %d", e.Status)
}

// Config is the operator configuration.
type Config struct {
	// URL is the OpenAI-compatible base URL including the version path, for
	// example http://gpu-box:10000/v1 (VECTORIZER_URL). Empty disables the
	// feature.
	URL string
	// Model is the served model name (VECTORIZER_MODEL, default
	// "Unlimited-SVG", the reference --served-model-name).
	Model string
	// Timeout bounds one redraw from the request to the last streamed byte,
	// queueing excluded (VECTORIZER_TIMEOUT, default 10m).
	Timeout time.Duration
	// Concurrency is how many redraws are sent to the model at once
	// (VECTORIZER_CONCURRENCY, default 1: the reference server runs
	// --max-num-seqs 1, so more would only queue there instead of here).
	Concurrency int
}

// Defaults applied by FromEnv and New.
const (
	DefaultModel       = "Unlimited-SVG"
	DefaultTimeout     = 10 * time.Minute
	DefaultConcurrency = 1
)

// FromEnv reads the VECTORIZER_* settings. An invalid value is dropped with
// the reason returned, never used; an invalid URL leaves the feature off.
func FromEnv() (Config, []string) {
	var problems []string
	cfg := Config{Model: DefaultModel, Timeout: DefaultTimeout, Concurrency: DefaultConcurrency}
	if v := strings.TrimSpace(os.Getenv("VECTORIZER_URL")); v != "" {
		if err := checkBaseURL(v); err != nil {
			problems = append(problems, "VECTORIZER_URL "+err.Error()+"; AI redraw disabled")
		} else {
			cfg.URL = strings.TrimRight(v, "/")
		}
	}
	if v := strings.TrimSpace(os.Getenv("VECTORIZER_MODEL")); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("VECTORIZER_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.Timeout = d
		} else {
			problems = append(problems, "VECTORIZER_TIMEOUT must be a positive duration such as 10m; using the default")
		}
	}
	if v := strings.TrimSpace(os.Getenv("VECTORIZER_CONCURRENCY")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Concurrency = n
		} else {
			problems = append(problems, "VECTORIZER_CONCURRENCY must be a positive whole number; using the default")
		}
	}
	return cfg, problems
}

// checkBaseURL accepts an absolute http(s) URL with a host and no query or
// fragment (the chat path is appended to it).
func checkBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("is not a URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("must start with http:// or https://")
	}
	if u.Host == "" {
		return errors.New("has no host")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("must not carry a query or fragment")
	}
	if u.User != nil {
		return errors.New("must not carry credentials")
	}
	return nil
}

// Client sends redraws to the model server. A nil *Client is a valid,
// disabled client: Enabled reports false and Redraw returns ErrNotConfigured.
type Client struct {
	cfg  Config
	http *http.Client
	sem  chan struct{}

	mu     sync.Mutex
	active map[string]bool // users with a redraw queued or running
}

// New builds a client, or returns nil when cfg.URL is empty (feature off).
func New(cfg Config) *Client {
	if cfg.URL == "" {
		return nil
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = DefaultConcurrency
	}
	return &Client{
		cfg: cfg,
		http: &http.Client{
			// The operator configured this host; never follow a redirect
			// somewhere else with the user's image.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		sem:    make(chan struct{}, cfg.Concurrency),
		active: map[string]bool{},
	}
}

// Enabled reports whether AI redraw is configured.
func (c *Client) Enabled() bool { return c != nil }

// Timeout is the per-redraw time limit (zero for a disabled client).
func (c *Client) Timeout() time.Duration {
	if c == nil {
		return 0
	}
	return c.cfg.Timeout
}

// Reserve claims the user's single redraw slot. It returns ErrBusy while one
// of theirs is queued or running, so one user cannot fill the model's queue.
// The returned release must be called exactly once when the redraw ends.
func (c *Client) Reserve(userID string) (release func(), err error) {
	if c == nil {
		return nil, ErrNotConfigured
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active[userID] {
		return nil, ErrBusy
	}
	c.active[userID] = true
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.active, userID)
			c.mu.Unlock()
		})
	}, nil
}

// CheckImage validates the client's input: a base64 PNG or JPEG data URL,
// within MaxImageBytes, exactly CanvasSize square. Only the header is decoded.
func CheckImage(dataURL string) error {
	const pngPrefix, jpegPrefix = "data:image/png;base64,", "data:image/jpeg;base64,"
	var b64 string
	switch {
	case strings.HasPrefix(dataURL, pngPrefix):
		b64 = dataURL[len(pngPrefix):]
	case strings.HasPrefix(dataURL, jpegPrefix):
		b64 = dataURL[len(jpegPrefix):]
	default:
		return ErrBadImage
	}
	if base64.StdEncoding.DecodedLen(len(b64)) > MaxImageBytes+3 {
		return ErrBadImage
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) > MaxImageBytes {
		return ErrBadImage
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (format != "png" && format != "jpeg") {
		return ErrBadImage
	}
	if cfg.Width != CanvasSize || cfg.Height != CanvasSize {
		return ErrBadImage
	}
	return nil
}

// Progress reports how much of the drawing has streamed in so far. Queued is
// true while the redraw waits for a free model slot.
type Progress struct {
	Queued   bool
	Received int // bytes of model output received
}

// Redraw sends one image (already checked with CheckImage) and returns the
// SVG document. photo selects the photo temperature. progress, when set, is
// called as the reply streams in (at most every progressEvery bytes).
func (c *Client) Redraw(ctx context.Context, imageDataURL string, photo bool, progress func(Progress)) (string, error) {
	if c == nil {
		return "", ErrNotConfigured
	}
	if progress == nil {
		progress = func(Progress) {}
	}
	progress(Progress{Queued: true})
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return "", ctxErr(ctx)
	}
	defer func() { <-c.sem }()

	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	progress(Progress{})

	temp := TemperatureGraphic
	if photo {
		temp = TemperaturePhoto
	}
	body, err := json.Marshal(map[string]any{
		"model": c.cfg.Model,
		"messages": []any{map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": imageDataURL}},
				map[string]any{"type": "text", "text": prompt},
			},
		}},
		"temperature":        temp,
		"top_p":              1,
		"top_k":              0,
		"repetition_penalty": 1,
		"max_tokens":         maxTokens,
		"stream":             true,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctxErr(ctx)
		}
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		snippet, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return "", &UpstreamError{Status: res.StatusCode, Body: string(snippet)}
	}
	text, finish, err := readStream(res.Body, progress)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctxErr(ctx)
		}
		return "", err
	}
	svg, err := ExtractSVG(text)
	if err != nil {
		if finish == "length" && errors.Is(err, ErrIncomplete) {
			return "", ErrIncomplete
		}
		return "", err
	}
	return svg, nil
}

func ctxErr(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrTimeout
	}
	return ctx.Err()
}

// progressEvery throttles progress callbacks to one per this many bytes.
const progressEvery = 4 << 10

// readStream reads an OpenAI-style server-sent event stream and returns the
// concatenated delta content and the last finish_reason. A non-stream JSON
// reply (a server that ignored stream:true) is accepted too.
func readStream(r io.Reader, progress func(Progress)) (string, string, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var out strings.Builder
	finish := ""
	lastReport := 0
	sawEvent := false
	var plain bytes.Buffer // non-SSE body, kept for the fallback
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(trimmed, "data:"):
				sawEvent = true
				data := strings.TrimSpace(trimmed[len("data:"):])
				if data == "[DONE]" {
					return out.String(), finish, nil
				}
				var chunk struct {
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
						FinishReason *string `json:"finish_reason"`
					} `json:"choices"`
				}
				if jerr := json.Unmarshal([]byte(data), &chunk); jerr != nil {
					return "", "", fmt.Errorf("vectorizer: unreadable stream event: %v", jerr)
				}
				for _, ch := range chunk.Choices {
					out.WriteString(ch.Delta.Content)
					if ch.FinishReason != nil && *ch.FinishReason != "" {
						finish = *ch.FinishReason
					}
				}
				if out.Len() > MaxSVGBytes {
					return "", "", ErrTooLarge
				}
				if out.Len()-lastReport >= progressEvery {
					lastReport = out.Len()
					progress(Progress{Received: out.Len()})
				}
			case !sawEvent:
				if plain.Len()+len(line) > MaxSVGBytes {
					return "", "", ErrTooLarge
				}
				plain.WriteString(line)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", "", fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
	}
	if sawEvent {
		// The stream ended without [DONE]: keep what arrived; ExtractSVG
		// decides whether it is a complete drawing.
		return out.String(), finish, nil
	}
	var whole struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(plain.Bytes(), &whole); err != nil || len(whole.Choices) == 0 {
		return "", "", errors.New("vectorizer: the model server's reply is not a chat completion")
	}
	return whole.Choices[0].Message.Content, whole.Choices[0].FinishReason, nil
}

// ExtractSVG returns the first complete <svg ...>...</svg> element of the
// model output, checked to be well-formed XML rooted at <svg> and within
// MaxSVGBytes. Output with an opening <svg but no matching close is
// ErrIncomplete (the model ran out of budget or was cut off).
func ExtractSVG(text string) (string, error) {
	start := indexSVGOpen(text)
	if start < 0 {
		return "", ErrIncomplete
	}
	end, err := svgElementEnd(text[start:])
	if err != nil {
		return "", err
	}
	svg := strings.TrimSpace(text[start : start+end])
	if len(svg) > MaxSVGBytes {
		return "", ErrTooLarge
	}
	return svg, nil
}

// indexSVGOpen finds "<svg" followed by whitespace, ">" or "/" (so "<svgfoo"
// is not taken for the root).
func indexSVGOpen(s string) int {
	off := 0
	for {
		i := strings.Index(s[off:], "<svg")
		if i < 0 {
			return -1
		}
		i += off
		if j := i + len("<svg"); j < len(s) {
			switch s[j] {
			case ' ', '\t', '\n', '\r', '>', '/':
				return i
			}
		}
		off = i + 1
	}
}

// svgElementEnd tokenizes from the <svg> start tag and returns the byte
// offset just past its matching end tag (Token checks that tags nest and
// match). Nested <svg> elements are handled by
// depth; a malformed document is ErrInvalidSVG and a truncated one is
// ErrIncomplete.
func svgElementEnd(s string) (int, error) {
	dec := xml.NewDecoder(strings.NewReader(s))
	dec.Strict = true
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return 0, ErrIncomplete
		}
		if err != nil {
			var se *xml.SyntaxError
			if errors.As(err, &se) && strings.Contains(se.Msg, "unexpected EOF") {
				return 0, ErrIncomplete
			}
			return 0, fmt.Errorf("%w: %v", ErrInvalidSVG, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth == 0 && t.Name.Local != "svg" {
				return 0, ErrInvalidSVG
			}
			depth++
		case xml.EndElement:
			depth--
			if depth < 0 {
				return 0, ErrInvalidSVG
			}
			if depth == 0 {
				return int(dec.InputOffset()), nil
			}
		}
	}
}
