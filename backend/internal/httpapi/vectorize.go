package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"

	"hycanvas/backend/internal/accounts"
	"hycanvas/backend/internal/authz"
	"hycanvas/backend/internal/jobs"
	"hycanvas/backend/internal/vectorizer"
)

// mountVectorizer wires the Vectorize panel's "AI redraw" method: an image the
// browser rendered and placed on the model's input square is redrawn as an
// editable SVG by the operator's image-to-SVG model (VECTORIZER_URL). The
// redraw runs as a job; the client polls GET /jobs/:id. Mounted always, so
// the client can ask whether the feature is configured.
func mountVectorizer(api chi.Router, vz *vectorizer.Client, acct *accounts.Service, reg *jobs.Registry) {
	api.Group(func(r chi.Router) {
		r.Use(requireAuth(acct))
		r.Get("/ai/vectorize/status", vectorizeStatusHandler(vz))
		r.Post("/ai/vectorize", vectorizeStartHandler(vz, acct, reg))
	})
}

// vectorizeStatusHandler reports whether AI redraw is configured on this
// instance. It says nothing about the model server's health: a configured but
// unreachable server fails the job with a clear message instead.
func vectorizeStatusHandler(vz *vectorizer.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"available": vz.Enabled()})
	}
}

// vectorizeProgress is the job's interim result while it runs.
type vectorizeProgress struct {
	Stage    string `json:"stage"` // "queued" | "drawing"
	Received int    `json:"received"`
}

// vectorizeResult is the completed job's result.
type vectorizeResult struct {
	SVG string `json:"svg"`
}

// maxVectorizeBody bounds the JSON body: the base64 image (at most
// vectorizer.MaxImageBytes decoded, so about 4/3 of that encoded) plus a
// little JSON around it.
const maxVectorizeBody = vectorizer.MaxImageBytes*4/3 + 64<<10

func vectorizeStartHandler(vz *vectorizer.Client, acct *accounts.Service, reg *jobs.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			WorkspaceID string `json:"workspaceId"`
			Image       string `json:"image"` // data:image/png|jpeg;base64,... at 2048 x 2048
			Photo       bool   `json:"photo"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxVectorizeBody)).Decode(&body); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				problemWithCode(w, r, http.StatusRequestEntityTooLarge, "Payload Too Large", "the image is too large", "vectorize_image_too_large")
				return
			}
			problemWithCode(w, r, http.StatusBadRequest, "Bad Request", "invalid body", "invalid_body")
			return
		}
		if !aiAllow(r, acct, body.WorkspaceID, authz.AIUse) {
			problemWithCode(w, r, http.StatusForbidden, "Forbidden", "not a member of this workspace", "not_workspace_member")
			return
		}
		if !vz.Enabled() {
			problemWithCode(w, r, http.StatusConflict, "Conflict", "AI redraw is not set up on this server", "vectorizer_not_configured")
			return
		}
		if err := vectorizer.CheckImage(body.Image); err != nil {
			problemWithCode(w, r, http.StatusBadRequest, "Bad Request", "the image must be a PNG or JPEG of 2048 x 2048 pixels", "vectorize_invalid_image")
			return
		}
		u := userFrom(r.Context())
		release, err := vz.Reserve(u.ID)
		if err != nil {
			problemWithCode(w, r, http.StatusTooManyRequests, "Too Many Requests", "a redraw of yours is still running; wait for it to finish", "vectorize_busy")
			return
		}
		job := reg.Start(u.ID, "vectorize")
		image, photo, workspaceID := body.Image, body.Photo, body.WorkspaceID
		go func() {
			defer release()
			// The model call has its own timeout (VECTORIZER_TIMEOUT); this
			// outer bound also covers the wait for a free model slot.
			ctx, cancel := context.WithTimeout(context.Background(), 3*vz.Timeout())
			defer cancel()
			svg, err := vz.Redraw(ctx, image, photo, func(p vectorizer.Progress) {
				stage := "drawing"
				if p.Queued {
					stage = "queued"
				}
				reg.Progress(job.ID, vectorizeProgress{Stage: stage, Received: p.Received})
			})
			if err != nil {
				attrs := []any{"job", job.ID, "workspace", workspaceID, "err", err.Error()}
				var ue *vectorizer.UpstreamError
				if errors.As(err, &ue) {
					attrs = append(attrs, "status", ue.Status, "body", ue.Body)
				}
				slog.Warn("vectorize: redraw failed", attrs...)
				reg.Fail(job.ID, vectorizeFailMessage(err))
				return
			}
			reg.Complete(job.ID, vectorizeResult{SVG: svg}, nil)
		}()
		writeJSON(w, http.StatusOK, map[string]any{"jobId": job.ID})
	}
}

// vectorizeFailMessage gives the polled job a specific reason the panel can
// show as it is.
func vectorizeFailMessage(err error) string {
	var ue *vectorizer.UpstreamError
	switch {
	case errors.Is(err, vectorizer.ErrIncomplete):
		return "the model stopped before the drawing was finished; try again, or choose Photo for a detailed image"
	case errors.Is(err, vectorizer.ErrTooLarge):
		return "the drawing came out larger than the size limit; keep this image as a picture or use Trace"
	case errors.Is(err, vectorizer.ErrInvalidSVG):
		return "the model's drawing could not be read; try again"
	case errors.Is(err, vectorizer.ErrTimeout):
		return "the model took too long to draw this image"
	case errors.Is(err, vectorizer.ErrUnavailable):
		return "the AI redraw server could not be reached"
	case errors.As(err, &ue):
		return "the AI redraw server refused the request"
	default:
		return "the redraw failed"
	}
}
