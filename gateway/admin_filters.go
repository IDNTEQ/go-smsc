package gateway

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// Admin API of the filters (filters.go): blocked numbers (operator), sender
// ID and keyword rules (admin). Every change is in the audit log.

// filters answers 503 when the router has no filters.
func (a *AdminAPI) filters(w http.ResponseWriter) *Filters {
	f := a.router.Filters()
	if f == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the filters are not loaded"})
	}
	return f
}

// handleFilterSummary: how many numbers and rules there are.
func (a *AdminAPI) handleFilterSummary(w http.ResponseWriter, r *http.Request) {
	f := a.filters(w)
	if f == nil {
		return
	}
	senders, _ := f.Rules("senders")
	keywords, _ := f.Rules("keywords")
	writeJSON(w, http.StatusOK, map[string]int{"numbers": f.NumberCount(), "senders": len(senders), "keywords": len(keywords)})
}

func (a *AdminAPI) handleListNumbers(w http.ResponseWriter, r *http.Request) {
	f := a.filters(w)
	if f == nil {
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	list, next, err := f.ListNumbers(NumberQuery{Contains: q.Get("q"), After: q.Get("after"), Limit: limit})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"numbers": list, "next": next, "total": f.NumberCount()})
}

// auditList is up to 20 values, then how many more.
func auditList(values []string) []string {
	if len(values) <= 20 {
		return values
	}
	return append(values[:20:20], "and "+strconv.Itoa(len(values)-20)+" more")
}

func (a *AdminAPI) handleAddNumbers(w http.ResponseWriter, r *http.Request) {
	f := a.filters(w)
	if f == nil {
		return
	}
	var req struct {
		Numbers []string `json:"numbers"`
		Note    string   `json:"note"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	var numbers []string
	for _, n := range req.Numbers {
		if n = strings.TrimSpace(n); n != "" {
			numbers = append(numbers, n)
		}
	}
	if len(numbers) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "give at least one number"})
		return
	}
	if len(numbers) > 10000 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "at most 10000 numbers at a time; import a configuration for more"})
		return
	}
	added, err := f.AddNumbers(numbers, strings.TrimSpace(req.Note), GetPrincipal(r).User)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(added) > 0 {
		target := added[0]
		if len(added) > 1 {
			target = strconv.Itoa(len(added)) + " numbers"
		}
		detail := auditList(added)
		if req.Note != "" {
			detail = append([]string{"note: " + strings.TrimSpace(req.Note)}, detail...)
		}
		a.record(r, "filter.number.add", target, detail)
	}
	writeJSON(w, http.StatusOK, map[string]any{"added": len(added), "already": len(numbers) - len(added), "total": f.NumberCount()})
}

func (a *AdminAPI) handleRemoveNumber(w http.ResponseWriter, r *http.Request) {
	f := a.filters(w)
	if f == nil {
		return
	}
	n := r.PathValue("number")
	removed, err := f.RemoveNumbers([]string{n})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if len(removed) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": n + " is not blocked"})
		return
	}
	a.record(r, "filter.number.remove", removed[0], nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleFilterCheck answers whether a message would pass the filters now.
func (a *AdminAPI) handleFilterCheck(w http.ResponseWriter, r *http.Request) {
	f := a.filters(w)
	if f == nil {
		return
	}
	var req struct {
		Account string `json:"account"`
		From    string `json:"from"`
		To      string `json:"to"`
		Text    string `json:"text"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	hit := f.Check(req.Account, req.From, req.To, func() (string, bool) { return req.Text, true })
	out := map[string]any{"passes": hit == nil}
	if hit != nil {
		out["filter"], out["rule"], out["reason"] = hit.Filter, hit.Rule, hit.Reason()
	}
	writeJSON(w, http.StatusOK, out)
}

// ruleKind is "senders" or "keywords", from the request path.
func ruleKind(r *http.Request) string {
	rest := strings.TrimPrefix(r.URL.Path, "/admin/api/filters/")
	kind, _, _ := strings.Cut(rest, "/")
	return kind
}

// ruleAction is the audit action of a rule change: "filter.sender.create".
func ruleAction(kind, verb string) string {
	return "filter." + strings.TrimSuffix(kind, "s") + "." + verb
}

func (a *AdminAPI) handleListRules(w http.ResponseWriter, r *http.Request) {
	f := a.filters(w)
	if f == nil {
		return
	}
	rules, err := f.Rules(ruleKind(r))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, rules)
}

func (a *AdminAPI) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	f := a.filters(w)
	if f == nil {
		return
	}
	kind := ruleKind(r)
	var rule FilterRule
	if !decodeJSON(w, r, &rule) {
		return
	}
	if err := f.PutRule(kind, "", rule); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	saved := f.Rule(kind, rule.ID())
	a.record(r, ruleAction(kind, "create"), saved.Pattern, auditDiff(nil, saved))
	writeJSON(w, http.StatusCreated, saved)
}

func (a *AdminAPI) handleUpdateRule(w http.ResponseWriter, r *http.Request) {
	f := a.filters(w)
	if f == nil {
		return
	}
	kind, id := ruleKind(r), r.PathValue("id")
	old := f.Rule(kind, id)
	if old == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no rule " + id})
		return
	}
	var rule FilterRule
	if !decodeJSON(w, r, &rule) {
		return
	}
	if rule.Pattern == "" {
		rule.Pattern = old.Pattern
	}
	if err := f.PutRule(kind, id, rule); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errNoRule) {
			status = http.StatusNotFound
		}
		writeErr(w, status, err)
		return
	}
	saved := f.Rule(kind, rule.ID())
	a.record(r, ruleAction(kind, "update"), old.Pattern, auditDiff(old, saved))
	writeJSON(w, http.StatusOK, saved)
}

func (a *AdminAPI) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	f := a.filters(w)
	if f == nil {
		return
	}
	kind, id := ruleKind(r), r.PathValue("id")
	old := f.Rule(kind, id)
	if old == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no rule " + id})
		return
	}
	if err := f.DeleteRule(kind, id); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.record(r, ruleAction(kind, "delete"), old.Pattern, nil)
	w.WriteHeader(http.StatusNoContent)
}
