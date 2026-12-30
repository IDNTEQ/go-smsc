package gateway

import (
	"embed"
	"html"
	"io/fs"
	"net/http"
	"path"
	"runtime/debug"
	"strings"

	"github.com/idnteq/go-smsc/internal/idnteq"
)

//go:embed webui
var webUIFS embed.FS

// webUI is the embedded web UI: index.html (the admin pages' shell), app/
// (the pages), kit/ (the shared admin UI kit, vendored) and widgets.js (the
// dashboard widgets).
var webUI = func() fs.FS {
	sub, err := fs.Sub(webUIFS, "webui")
	if err != nil {
		panic(err)
	}
	return sub
}()

var indexTemplate = func() string {
	b, err := fs.ReadFile(webUI, "index.html")
	if err != nil {
		panic(err)
	}
	return string(b)
}()

// adminCSP is the Content-Security-Policy of the admin pages: everything from
// this origin only; the page may be framed by its own origin (the console
// opens it in a frame behind its proxy).
const adminCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; " +
	"font-src 'self'; connect-src 'self'; frame-ancestors 'self'; base-uri 'self'; form-action 'self'; object-src 'none'"

// AdminPageHandler serves the admin pages under /admin/: every path gets
// index.html, with the base URL (behind a proxy prefix too) and whether the
// page is embedded in the IDNTEQ console. The pages route by path.
func AdminPageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embed := ""
		if idnteq.Embedded(r) {
			embed = "1"
		}
		page := strings.NewReplacer(
			"{{BASE}}", html.EscapeString(idnteq.Prefix(r)+"/admin/"),
			"{{EMBED}}", embed,
		).Replace(indexTemplate)
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", adminCSP)
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(page))
	})
}

// staticTypes are the content types of the files under /ui/.
var staticTypes = map[string]string{
	".js":    "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".woff2": "font/woff2",
	".svg":   "image/svg+xml",
	".json":  "application/json",
	".txt":   "text/plain; charset=utf-8",
	".md":    "text/plain; charset=utf-8",
}

// StaticUIHandler serves the UI's files under /ui/ without sign-in: the
// widgets module (/ui/widgets.js, integration contract section 3), the pages'
// scripts and the kit. They hold no data. index.html is not served here.
func StaticUIHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+strings.TrimPrefix(r.URL.Path, "/ui/")), "/")
		ext := path.Ext(name)
		ctype, ok := staticTypes[ext]
		if !ok || name == "index.html" {
			http.NotFound(w, r)
			return
		}
		b, err := fs.ReadFile(webUI, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Content-Type", ctype)
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(b)
	})
}

// Manifest is what this instance offers the IDNTEQ console (integration
// contract section 1).
//
// fiveG adds the 5G core page and widget (the 5G module runs).
func Manifest(instance string, identity, fiveG bool) idnteq.Manifest {
	caps := []string{idnteq.CapMetrics, idnteq.CapWidgets, idnteq.CapEmbed}
	if identity {
		caps = append(caps, idnteq.CapIdentity)
	}
	attrs := []string{"instance"}
	m := idnteq.Manifest{
		Product:      "go-smsc",
		Name:         "go-smsc",
		Version:      Version,
		Commit:       buildCommit(),
		Instance:     instance,
		Stages:       []string{stageName},
		Capabilities: caps,
		Pages: []idnteq.Page{
			{Function: "dashboard", Label: "Dashboard", Path: "/admin/"},
			{Function: "clients", Label: "ESME accounts", Path: "/admin/accounts"},
			{Function: "sessions", Label: "Sessions", Path: "/admin/sessions"},
			{Function: "links", Label: "Next-hop pools", Path: "/admin/pools"},
			{Function: "routes", Label: "Routes", Path: "/admin/routes"},
			{Function: "queues", Label: "Queues", Path: "/admin/queues"},
			{Function: "logs", Label: "Messages", Path: "/admin/messages"},
			{Function: "billing", Label: "CDRs", Path: "/admin/cdrs", Roles: []string{RoleBilling}},
			{Function: "filters", Label: "Filters", Path: "/admin/filters"},
			{Function: "audit", Label: "Audit log", Path: "/admin/audit"},
			{Function: "keys", Label: "API keys", Path: "/admin/keys", Role: RoleAdmin},
			{Function: "devices", Label: "Devices", Path: "/admin/devices"},
			{Function: "settings", Label: "Users", Path: "/admin/users", Role: RoleAdmin},
			{Function: "config", Label: "Configuration", Path: "/admin/config", Role: RoleAdmin},
		},
		Widgets: []idnteq.Widget{
			{Tag: "idnteq-smsc-orbit", Name: "Session orbit", Size: "wide", Attributes: attrs},
			{Tag: "idnteq-smsc-queue-tower", Name: "Queue", Size: "medium", Attributes: attrs},
			{Tag: "idnteq-smsc-throttle", Name: "Throttling", Size: "medium", Attributes: attrs},
			{Tag: "idnteq-smsc-events", Name: "Session events", Size: "medium", Attributes: attrs},
			{Tag: "idnteq-smsc-paths", Name: "Delivery paths", Size: "medium", Attributes: attrs},
		},
	}
	if fiveG {
		m.Pages = append(m.Pages, idnteq.Page{Function: "core", Label: "5G core", Path: "/admin/5g"})
		m.Widgets = append(m.Widgets, idnteq.Widget{Tag: "idnteq-smsc-core", Name: "5G core", Size: "medium", Attributes: attrs})
	}
	return m
}

// buildCommit is Commit, or the VCS revision Go recorded in the binary.
func buildCommit() string {
	if Commit != "" {
		return Commit
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 7 {
				return s.Value[:7]
			}
		}
	}
	return ""
}

// RegisterUIRoutes mounts the admin pages, the static UI files, the root
// redirect and the manifest.
func RegisterUIRoutes(mux *http.ServeMux, manifest idnteq.Manifest) {
	pages := AdminPageHandler()
	mux.Handle("GET /admin/", pages)
	mux.HandleFunc("GET /admin/api/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such API"})
	})
	mux.Handle("GET /ui/", StaticUIHandler())
	mux.Handle("GET "+idnteq.ManifestPath, idnteq.ManifestHandler(manifest))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		// Relative, so it works under a proxy prefix too.
		w.Header().Set("Location", "admin/")
		w.WriteHeader(http.StatusFound)
	})
}
