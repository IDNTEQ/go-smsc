package gateway

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"
)

// Admin API of the CDRs (cdr.go) and of the settings (settings.go). Viewers
// and the billing role read the CDRs; a CSV download is in the audit log.

// cdrQuery reads the filter of a CDR request: from, to (RFC 3339 or a date;
// to is exclusive), account, event, outcome, before, limit.
func cdrQuery(r *http.Request) (CDRQuery, error) {
	v := r.URL.Query()
	from, err := parseCDRTime(v.Get("from"))
	if err != nil {
		return CDRQuery{}, err
	}
	to, err := parseCDRTime(v.Get("to"))
	if err != nil {
		return CDRQuery{}, err
	}
	limit, _ := strconv.Atoi(v.Get("limit"))
	return CDRQuery{From: from, To: to, Account: v.Get("account"), Event: v.Get("event"), Outcome: v.Get("outcome"), Before: v.Get("before"), Limit: limit}, nil
}

func (a *AdminAPI) handleListCDRs(w http.ResponseWriter, r *http.Request) {
	q, err := cdrQuery(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	records, next, err := a.router.cdrs.List(q)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": records, "next": next})
}

func (a *AdminAPI) handleCDRSummary(w http.ResponseWriter, r *http.Request) {
	q, err := cdrQuery(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	accounts, err := a.router.cdrs.Summary(q)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": accounts})
}

// handleCDRExport sends the matching CDRs as a CSV file, oldest first.
func (a *AdminAPI) handleCDRExport(w http.ResponseWriter, r *http.Request) {
	q, err := cdrQuery(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	name := "go-smsc-cdr"
	if a.auth.Instance != "" {
		name += "-" + fileSafe(a.auth.Instance)
	}
	if !q.From.IsZero() {
		name += "-from-" + q.From.UTC().Format("20060102T150405Z")
	}
	if !q.To.IsZero() {
		name += "-to-" + q.To.UTC().Format("20060102T150405Z")
	}
	h := w.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
	h.Set("Cache-Control", "no-store")
	// A long range takes longer than the server's write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(15 * time.Minute))
	n, err := a.router.cdrs.WriteCSV(w, q)
	if err != nil {
		a.logger.Warn("CDR export ended early", zap.Error(err))
	}
	a.record(r, "cdr.export", cdrRange(q), append(cdrFilterWords(q), "records: "+strconv.Itoa(n)))
}

// fileSafe keeps letters, digits, dots, dashes and underscores.
func fileSafe(s string) string {
	return strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' {
			return c
		}
		return '_'
	}, s)
}

// cdrRange is the time range of a query in words, for the audit log.
func cdrRange(q CDRQuery) string {
	f, t := "start", "now"
	if !q.From.IsZero() {
		f = q.From.UTC().Format(time.RFC3339)
	}
	if !q.To.IsZero() {
		t = q.To.UTC().Format(time.RFC3339)
	}
	return f + " to " + t
}

func cdrFilterWords(q CDRQuery) []string {
	var out []string
	for _, kv := range [][2]string{{"account", q.Account}, {"event", q.Event}, {"outcome", q.Outcome}} {
		if kv[1] != "" {
			out = append(out, kv[0]+": "+kv[1])
		}
	}
	return out
}

// --- Settings ---

func (a *AdminAPI) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.router.settings.Get())
}

func (a *AdminAPI) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	if a.router.settings == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the settings are not loaded"})
		return
	}
	before := a.router.settings.Get()
	s := before
	if !decodeJSON(w, r, &s) {
		return
	}
	if err := a.router.settings.Put(s); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if d := auditDiff(&before, &s); len(d) > 0 {
		a.record(r, "settings.update", "settings", d)
	}
	_ = a.router.cdrs.Prune(r.Context())
	writeJSON(w, http.StatusOK, s)
}
