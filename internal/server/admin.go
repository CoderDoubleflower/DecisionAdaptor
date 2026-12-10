package server

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/CoderDoubleflower/DecisionAdaptor/internal/bridge"
	"github.com/CoderDoubleflower/DecisionAdaptor/internal/keyring"
)

//go:embed web/*
var adminFiles embed.FS

const adminBodyLimit = 32 << 10

func (s *Server) admin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	if s.cfg.Sub2APIBaseURL == "" {
		writeError(w, 404, "request_error", "not_found", "Endpoint not found")
		return
	}
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'self'")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	if strings.HasPrefix(r.URL.Path, "/admin/api/") {
		s.adminAPI(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, 405, "request_error", "method_not_allowed", "HTTP method not allowed")
		return
	}
	// Preserve a unique bootstrap token through the slash redirect. The static
	// /admin/ page consumes it and clears the URL; only API Bearer authorization
	// can authenticate it. Never render the token into HTML or trust URL roles.
	if r.URL.Path == "/admin" {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query["token"]) > 1 || len(query["theme"]) > 1 ||
			(len(query["token"]) == 1 && !validSub2Token(query.Get("token"))) {
			writeError(w, 400, "request_error", "invalid_sso_parameters", "Invalid Sub2API sign-in parameters")
			return
		}
		clean := url.Values{}
		if token := query.Get("token"); token != "" {
			clean.Set("token", token)
		}
		if theme := query.Get("theme"); theme == "light" || theme == "dark" {
			clean.Set("theme", theme)
		}
		location := "admin/"
		if encoded := clean.Encode(); encoded != "" {
			location += "?" + encoded
		}
		// A relative Location retains an external reverse-proxy path prefix.
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	asset, contentType := "", ""
	switch r.URL.Path {
	case "/admin/":
		asset, contentType = "index.html", "text/html; charset=utf-8"
	case "/admin/app.js":
		asset, contentType = "app.js", "text/javascript; charset=utf-8"
	case "/admin/styles.css":
		asset, contentType = "styles.css", "text/css; charset=utf-8"
	default:
		writeError(w, 404, "request_error", "not_found", "Endpoint not found")
		return
	}
	data, err := adminFiles.ReadFile("web/" + asset)
	if err != nil {
		writeError(w, 500, "server_error", "admin_asset_unavailable", "Management page is unavailable")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (s *Server) adminAPI(w http.ResponseWriter, r *http.Request) {
	token, failure := s.adminAuth.authorize(r)
	if failure != nil {
		if failure.status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="sub2api-administrator"`)
		}
		writeError(w, failure.status, "authentication_error", failure.code, failure.message)
		return
	}
	if r.URL.Path == "/admin/api/state" {
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		writeJSON(w, 200, struct {
			keyring.Snapshot
			Version       string `json:"version"`
			Model         string `json:"model"`
			SelectionMode string `json:"selection_mode"`
		}{Snapshot: s.manager.Snapshot(), Version: s.build.Version, Model: s.cfg.OpenAIModel, SelectionMode: "availability"})
		return
	}
	if r.URL.Path == "/admin/api/keys" {
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		var input struct {
			Name string `json:"name"`
			Key  string `json:"key"`
		}
		if !decodeAdminBody(w, r, &input, "name", "key") {
			return
		}
		if input.Key == token || strings.Contains(input.Name, token) {
			writeError(w, 400, "management_error", "invalid_upstream_key", "Session credentials cannot be stored as an upstream key or name")
			return
		}
		view, err := s.manager.Add(input.Name, input.Key)
		if err != nil {
			writeManagementError(w, err)
			return
		}
		s.logger.Info("management_key_added", "key_id", view.ID)
		writeJSON(w, http.StatusCreated, view)
		return
	}
	const prefix = "/admin/api/keys/"
	if !strings.HasPrefix(r.URL.Path, prefix) || !validKeyID(strings.TrimPrefix(r.URL.Path, prefix)) {
		writeError(w, 404, "request_error", "not_found", "Endpoint not found")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, prefix)
	switch r.Method {
	case http.MethodPatch:
		var input struct {
			Name    *string `json:"name"`
			Enabled *bool   `json:"enabled"`
		}
		if !decodeAdminBody(w, r, &input, "name", "enabled") {
			return
		}
		if input.Name == nil && input.Enabled == nil {
			writeError(w, 400, "request_error", "invalid_management_request", "Provide a name or enabled state")
			return
		}
		if input.Name != nil && strings.Contains(*input.Name, token) {
			writeError(w, 400, "management_error", "invalid_key_name", "Session credentials cannot be stored in key names")
			return
		}
		view, err := s.manager.Update(id, input.Name, input.Enabled)
		if err != nil {
			writeManagementError(w, err)
			return
		}
		s.logger.Info("management_key_updated", "key_id", view.ID, "enabled", view.Enabled)
		writeJSON(w, 200, view)
	case http.MethodDelete:
		if err := s.manager.Delete(id); err != nil {
			writeManagementError(w, err)
			return
		}
		s.logger.Info("management_key_deleted", "key_id", id)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "PATCH, DELETE")
		writeError(w, 405, "request_error", "method_not_allowed", "HTTP method not allowed")
	}
}

func validKeyID(id string) bool {
	if !strings.HasPrefix(id, "key_") || len(id) < 5 || len(id) > 24 {
		return false
	}
	for _, c := range id[4:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func decodeAdminBody(w http.ResponseWriter, r *http.Request, target any, allowed ...string) bool {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		writeError(w, 415, "request_error", "json_required", "Content-Type must be application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, adminBodyLimit)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, 413, "request_error", "request_too_large", "Management request exceeded the size limit")
		} else {
			writeError(w, 400, "request_error", "invalid_management_request", "Could not read the management request")
		}
		return false
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || bridge.ValidateJSONDocument(data) != nil {
		writeError(w, 400, "request_error", "invalid_management_request", "Invalid management JSON object")
		return false
	}
	// encoding/json matches struct members case-insensitively. Check exact
	// names first so "enabled" and "Enabled" cannot silently override one another.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		writeError(w, 400, "request_error", "invalid_management_request", "Invalid management JSON object")
		return false
	}
	for name, value := range fields {
		known := false
		for _, candidate := range allowed {
			known = known || name == candidate
		}
		if !known || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			writeError(w, 400, "request_error", "invalid_management_request", "Invalid management JSON fields")
			return false
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, 400, "request_error", "invalid_management_request", "Invalid management JSON fields")
		return false
	}
	return true
}

func writeManagementError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, keyring.ErrNotFound):
		writeError(w, 404, "management_error", "key_not_found", "The upstream key no longer exists")
	case errors.Is(err, keyring.ErrDuplicate):
		writeError(w, 409, "management_error", "duplicate_key", "This upstream key is already configured")
	case errors.Is(err, keyring.ErrLimit):
		writeError(w, 409, "management_error", "key_limit", "At most 128 upstream keys can be configured")
	case errors.Is(err, keyring.ErrInvalidKey):
		writeError(w, 400, "management_error", "invalid_upstream_key", "Provide a distinct printable upstream key without whitespace")
	case errors.Is(err, keyring.ErrInvalidName):
		writeError(w, 400, "management_error", "invalid_key_name", "Key names must be at most 80 characters without control characters")
	default:
		writeError(w, 503, "management_error", "persistence_failed", "The change could not be saved; check the data volume")
	}
}
