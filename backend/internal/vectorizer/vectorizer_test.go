package vectorizer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func pngDataURL(t *testing.T, w, h int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(1, 1, color.RGBA{255, 0, 0, 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestCheckImage(t *testing.T) {
	if err := CheckImage(pngDataURL(t, CanvasSize, CanvasSize)); err != nil {
		t.Fatalf("2048 PNG rejected: %v", err)
	}
	var jb bytes.Buffer
	if err := jpeg.Encode(&jb, image.NewRGBA(image.Rect(0, 0, CanvasSize, CanvasSize)), nil); err != nil {
		t.Fatal(err)
	}
	if err := CheckImage("data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jb.Bytes())); err != nil {
		t.Fatalf("2048 JPEG rejected: %v", err)
	}
	bad := map[string]string{
		"wrong size":      pngDataURL(t, 100, 100),
		"not square":      pngDataURL(t, CanvasSize, 100),
		"gif mime":        "data:image/gif;base64,R0lGODlhAQABAAAAACw=",
		"svg mime":        "data:image/svg+xml;base64,PHN2Zy8+",
		"not a data url":  "https://example.com/a.png",
		"broken base64":   "data:image/png;base64,@@@",
		"png label, junk": "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("not an image")),
		"empty":           "",
	}
	for name, in := range bad {
		if err := CheckImage(in); !errors.Is(err, ErrBadImage) {
			t.Errorf("%s: got %v, want ErrBadImage", name, err)
		}
	}
	huge := "data:image/png;base64," + strings.Repeat("A", (MaxImageBytes/3+16)*4)
	if err := CheckImage(huge); !errors.Is(err, ErrBadImage) {
		t.Errorf("oversized: got %v", err)
	}
}

func TestExtractSVG(t *testing.T) {
	cases := []struct {
		name, in, want string
		err            error
	}{
		{"plain", `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="1" height="1"/></svg>`,
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="1" height="1"/></svg>`, nil},
		{"prose around", "Here you go:\n```svg\n<svg><g><path d=\"M0 0\"/></g></svg>\n```\nthanks",
			`<svg><g><path d="M0 0"/></g></svg>`, nil},
		{"nested svg", `<svg><svg><rect/></svg><circle/></svg> trailing <svg/>`,
			`<svg><svg><rect/></svg><circle/></svg>`, nil},
		{"svgfoo is not the root", `<svgfoo/> <svg><rect/></svg>`, `<svg><rect/></svg>`, nil},
		{"truncated", `<svg><g><rect width="1"`, "", ErrIncomplete},
		{"unclosed root", `<svg><g><rect/></g>`, "", ErrIncomplete},
		{"no svg", `I cannot draw that.`, "", ErrIncomplete},
		{"mismatched tags", `<svg><g></rect></svg>`, "", ErrInvalidSVG},
	}
	for _, c := range cases {
		got, err := ExtractSVG(c.in)
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("%s: err %v, want %v", c.name, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("VECTORIZER_URL", " http://gpu:10000/v1/ ")
	t.Setenv("VECTORIZER_MODEL", "")
	t.Setenv("VECTORIZER_TIMEOUT", "90s")
	t.Setenv("VECTORIZER_CONCURRENCY", "2")
	cfg, problems := FromEnv()
	if len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	if cfg.URL != "http://gpu:10000/v1" || cfg.Model != DefaultModel || cfg.Timeout != 90*time.Second || cfg.Concurrency != 2 {
		t.Fatalf("cfg = %+v", cfg)
	}

	for _, bad := range []string{"gpu:10000", "ftp://gpu/v1", "http:///v1", "http://gpu/v1?x=1", "http://u:p@gpu/v1"} {
		t.Setenv("VECTORIZER_URL", bad)
		cfg, problems := FromEnv()
		if cfg.URL != "" || len(problems) != 1 {
			t.Errorf("%q: url %q problems %v", bad, cfg.URL, problems)
		}
	}
	t.Setenv("VECTORIZER_URL", "")
	t.Setenv("VECTORIZER_TIMEOUT", "soon")
	t.Setenv("VECTORIZER_CONCURRENCY", "0")
	cfg, problems = FromEnv()
	if cfg.Timeout != DefaultTimeout || cfg.Concurrency != DefaultConcurrency || len(problems) != 2 {
		t.Fatalf("defaults not kept: %+v %v", cfg, problems)
	}
	if New(cfg) != nil {
		t.Fatal("New without URL must be nil (feature off)")
	}
}

func TestNilClientIsDisabled(t *testing.T) {
	var c *Client
	if c.Enabled() {
		t.Fatal("nil client enabled")
	}
	if _, err := c.Redraw(context.Background(), "", false, nil); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Redraw: %v", err)
	}
	if _, err := c.Reserve("u"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("Reserve: %v", err)
	}
}

func TestReserveOnePerUser(t *testing.T) {
	c := New(Config{URL: "http://x/v1"})
	rel, err := c.Reserve("alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reserve("alice"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second reserve: %v", err)
	}
	relB, err := c.Reserve("bob")
	if err != nil {
		t.Fatalf("other user blocked: %v", err)
	}
	rel()
	rel() // idempotent
	if _, err := c.Reserve("alice"); err != nil {
		t.Fatalf("after release: %v", err)
	}
	relB()
}

// sse writes an OpenAI-style event stream of the given content pieces.
func sse(w http.ResponseWriter, pieces []string, finish string, done bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	for i, p := range pieces {
		var fr any
		if i == len(pieces)-1 && finish != "" {
			fr = finish
		}
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": p}, "finish_reason": fr}}})
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	if done {
		io.WriteString(w, "data: [DONE]\n\n")
	}
}

func TestRedrawStreams(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		big := strings.Repeat(`<rect x="1" y="1" width="2" height="2" fill="#123456"/>`, 200)
		sse(w, []string{"<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 2048 2048\">", big, "</svg>"}, "stop", true)
	}))
	defer srv.Close()

	c := New(Config{URL: srv.URL + "/v1"})
	var mu sync.Mutex
	var seen []Progress
	img := pngDataURL(t, CanvasSize, CanvasSize)
	svg, err := c.Redraw(context.Background(), img, true, func(p Progress) {
		mu.Lock()
		seen = append(seen, p)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(svg, "<svg") || !strings.HasSuffix(svg, "</svg>") {
		t.Fatalf("svg = %.80q", svg)
	}
	if got["model"] != DefaultModel || got["stream"] != true || got["temperature"] != TemperaturePhoto || got["max_tokens"] != float64(maxTokens) {
		t.Fatalf("request = %v", got)
	}
	msgs := got["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	if content[0].(map[string]any)["image_url"].(map[string]any)["url"] != img || content[1].(map[string]any)["text"] != prompt {
		t.Fatalf("content = %v", content)
	}
	if len(seen) < 3 || !seen[0].Queued || seen[1].Queued || seen[len(seen)-1].Received == 0 {
		t.Fatalf("progress = %+v", seen)
	}
}

func TestRedrawGraphicTemperature(t *testing.T) {
	var temp any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		temp = body["temperature"]
		sse(w, []string{"<svg/>"}, "stop", true)
	}))
	defer srv.Close()
	if _, err := New(Config{URL: srv.URL}).Redraw(context.Background(), "x", false, nil); err != nil {
		t.Fatal(err)
	}
	if temp != TemperatureGraphic {
		t.Fatalf("temperature %v", temp)
	}
}

func TestRedrawCutOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, []string{"<svg><g>", "<rect/>"}, "length", true)
	}))
	defer srv.Close()
	if _, err := New(Config{URL: srv.URL}).Redraw(context.Background(), "x", false, nil); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("err = %v", err)
	}
}

func TestRedrawStreamWithoutDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, []string{"<svg>", "</svg>"}, "stop", false)
	}))
	defer srv.Close()
	svg, err := New(Config{URL: srv.URL}).Redraw(context.Background(), "x", false, nil)
	if err != nil || svg != "<svg></svg>" {
		t.Fatalf("%q %v", svg, err)
	}
}

func TestRedrawNonStreamReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok <svg><rect/></svg>"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	svg, err := New(Config{URL: srv.URL}).Redraw(context.Background(), "x", false, nil)
	if err != nil || svg != "<svg><rect/></svg>" {
		t.Fatalf("%q %v", svg, err)
	}
}

func TestRedrawUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model not loaded", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	_, err := New(Config{URL: srv.URL}).Redraw(context.Background(), "x", false, nil)
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.Status != http.StatusServiceUnavailable || !strings.Contains(ue.Body, "model not loaded") {
		t.Fatalf("err = %v", err)
	}
}

func TestRedrawDoesNotFollowRedirects(t *testing.T) {
	hit := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	_, err := New(Config{URL: srv.URL}).Redraw(context.Background(), "x", false, nil)
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.Status != http.StatusTemporaryRedirect || hit {
		t.Fatalf("err = %v, followed = %v", err, hit)
	}
}

func TestRedrawUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if _, err := New(Config{URL: url}).Redraw(context.Background(), "x", false, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
}

func TestRedrawTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, []string{"<svg>"}, "", false)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	_, err := New(Config{URL: srv.URL, Timeout: 150 * time.Millisecond}).Redraw(context.Background(), "x", false, nil)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v", err)
	}
}

func TestRedrawTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		piece := strings.Repeat("<rect/>", 64<<10)
		pieces := []string{"<svg>"}
		for n := 0; n*len(piece) <= MaxSVGBytes; n++ {
			pieces = append(pieces, piece)
		}
		sse(w, pieces, "", false)
	}))
	defer srv.Close()
	if _, err := New(Config{URL: srv.URL}).Redraw(context.Background(), "x", false, nil); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestRedrawConcurrencyLimit(t *testing.T) {
	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		sse(w, []string{"<svg/>"}, "stop", true)
	}))
	defer srv.Close()
	c := New(Config{URL: srv.URL, Concurrency: 1})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Redraw(context.Background(), "x", false, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if maxInFlight != 1 {
		t.Fatalf("max in flight %d, want 1", maxInFlight)
	}
}

func TestRedrawQueuedCancel(t *testing.T) {
	c := New(Config{URL: "http://127.0.0.1:1", Concurrency: 1})
	c.sem <- struct{}{} // the only slot is taken
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Redraw(ctx, "x", false, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
