package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"hycanvas/backend/internal/vectorizer"
)

func TestVectorizeStatus(t *testing.T) {
	cases := []struct {
		name string
		vz   *vectorizer.Client
		want bool
	}{
		{"not configured", nil, false},
		{"configured", vectorizer.New(vectorizer.Config{URL: "http://gpu:10000/v1"}), true},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		vectorizeStatusHandler(c.vz)(rec, httptest.NewRequest(http.MethodGet, "/api/v1/ai/vectorize/status", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", c.name, rec.Code)
		}
		var body struct {
			Available bool `json:"available"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if body.Available != c.want {
			t.Fatalf("%s: available = %v", c.name, body.Available)
		}
	}
}

func TestVectorizeFailMessage(t *testing.T) {
	generic := vectorizeFailMessage(errors.New("boom"))
	seen := map[string]error{}
	for _, err := range []error{
		vectorizer.ErrIncomplete,
		vectorizer.ErrTooLarge,
		vectorizer.ErrInvalidSVG,
		vectorizer.ErrTimeout,
		fmt.Errorf("%w: dial tcp: refused", vectorizer.ErrUnavailable),
		&vectorizer.UpstreamError{Status: http.StatusServiceUnavailable},
	} {
		msg := vectorizeFailMessage(err)
		if msg == generic {
			t.Errorf("%v: got the generic message", err)
		}
		if prev, dup := seen[msg]; dup {
			t.Errorf("%v and %v share the message %q", prev, err, msg)
		}
		seen[msg] = err
	}
}
