package tickets

import (
	"bytes"
	"context"
	"io"

	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/use-vera/backend/internal/auth"

	"time"

	"github.com/go-chi/chi/v5"
	"github.com/use-vera/backend/internal/httpx"
	"github.com/use-vera/backend/internal/ratelimit"
)

var limitExport = ratelimit.Rule{Name: "export", Max: 60, Per: time.Hour}

func (h *Handlers) insightRoutes(r chi.Router) {
	r.Get("/events/{eventID}/sales", h.sales)
	r.Get("/events/{eventID}/insights", h.insights)
	r.With(h.limiter.Middleware(limitExport, principalKey)).Get("/events/{eventID}/exports/attendees.csv", h.exportAttendees)
	r.With(h.limiter.Middleware(limitExport, principalKey)).Get("/events/{eventID}/exports/sales.csv", h.exportSales)
}

// dateQuery reads an optional ?date= (a date id) from the query.
func dateQuery(w http.ResponseWriter, r *http.Request) (string, bool) {
	dateID := strings.ToLower(r.URL.Query().Get("date"))
	if dateID != "" && !uuidLike.MatchString(dateID) {
		httpx.Error(w, r, errEventNotFound)
		return "", false
	}
	return dateID, true
}

func (h *Handlers) sales(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	dateID, ok := dateQuery(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit == 0 {
		limit = 50
	}
	page, err := h.service.Sales(r.Context(), p, id, dateID, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func (h *Handlers) insights(w http.ResponseWriter, r *http.Request) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	dateID, ok := dateQuery(w, r)
	if !ok {
		return
	}
	insights, err := h.service.Insights(r.Context(), p, id, dateID)
	if err != nil {
		httpx.Error(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, insights)
}

func (h *Handlers) exportAttendees(w http.ResponseWriter, r *http.Request) {
	h.export(w, r, "attendees", h.service.ExportAttendees)
}

func (h *Handlers) exportSales(w http.ResponseWriter, r *http.Request) {
	h.export(w, r, "sales", h.service.ExportSales)
}

// export builds the file first, so a failure part-way answers with an
// error rather than half a spreadsheet.
func (h *Handlers) export(w http.ResponseWriter, r *http.Request, name string,
	write func(ctx context.Context, organizer auth.Principal, eventID, dateID string, out io.Writer) error) {
	p, id, ok := eventFromPath(w, r)
	if !ok {
		return
	}
	dateID, ok := dateQuery(w, r)
	if !ok {
		return
	}
	var file bytes.Buffer
	if err := write(r.Context(), p, id, dateID, &file); err != nil {
		httpx.Error(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="vera-%s-%s.csv"`, name, id[:8]))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(file.Bytes())
}
