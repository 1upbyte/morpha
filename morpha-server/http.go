package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}
func apiError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func (a *Service) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := a.s.db.PingContext(r.Context()); err != nil {
			apiError(w, 503, "database unavailable")
			return
		}
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /v1/builds", a.submitHTTP)
	mux.HandleFunc("GET /v1/builds", a.listHTTP)
	mux.HandleFunc("GET /v1/builds/{id}", a.jobHTTP)
	mux.HandleFunc("GET /v1/builds/{id}/apk", func(w http.ResponseWriter, r *http.Request) { a.fileHTTP(w, r, "result.apk") })
	mux.HandleFunc("GET /v1/builds/{id}/logs", func(w http.ResponseWriter, r *http.Request) { a.fileHTTP(w, r, "build.log") })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") || !a.s.authorized(r.Context(), strings.TrimPrefix(auth, "Bearer ")) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="morpha"`)
			apiError(w, 401, "unauthorized")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *Service) submitHTTP(w http.ResponseWriter, r *http.Request) {
	if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != "application/json" {
		apiError(w, 415, "Content-Type must be application/json")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var request BuildRequest
	if err := decodeStrict(r.Body, &request); err != nil {
		apiError(w, 400, "invalid build JSON: "+err.Error())
		return
	}
	if err := request.normalize(); err != nil {
		apiError(w, 400, err.Error())
		return
	}
	a.files.RLock()
	defer a.files.RUnlock()
	j, reused, err := a.s.submit(r.Context(), request, a.engine.Identity())
	if err != nil {
		slog.Error("submit build", "error", err)
		apiError(w, 500, "cannot persist build")
		return
	}
	if j.Status == "succeeded" {
		f, readErr := regularFile(filepath.Join(a.c.DataDir, "jobs", j.ID, "result.apk"))
		if readErr == nil {
			f.Close()
		} else {
			if err = a.s.finish(j.ID, "expired", "stored APK is missing", nil); err != nil {
				apiError(w, 500, "cannot persist build")
				return
			}
			j, reused, err = a.s.submit(r.Context(), request, a.engine.Identity())
			if err != nil {
				apiError(w, 500, "cannot persist build")
				return
			}
		}
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
	w.Header().Set("Location", "/v1/builds/"+j.ID)
	status := http.StatusAccepted
	if reused {
		status = http.StatusOK
	}
	writeJSON(w, status, struct {
		Job    Job  `json:"job"`
		Reused bool `json:"reused"`
	}{j, reused})
}

func (a *Service) listHTTP(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			apiError(w, 400, "limit must be 1-100")
			return
		}
		limit = n
	}
	before := r.URL.Query().Get("before")
	if before != "" && !idRE.MatchString(before) {
		apiError(w, 400, "invalid before cursor")
		return
	}
	jobs, err := a.s.list(r.Context(), before, limit)
	if errors.Is(err, sql.ErrNoRows) {
		apiError(w, 400, "unknown before cursor")
		return
	}
	if err != nil {
		apiError(w, 500, "cannot read builds")
		return
	}
	next := ""
	if len(jobs) == limit {
		next = jobs[len(jobs)-1].ID
	}
	writeJSON(w, 200, struct {
		Jobs []Job  `json:"jobs"`
		Next string `json:"next_cursor,omitempty"`
	}{jobs, next})
}

func (a *Service) jobHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idRE.MatchString(id) {
		apiError(w, 404, "build not found")
		return
	}
	j, err := a.s.get(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		apiError(w, 404, "build not found")
		return
	}
	if err != nil {
		apiError(w, 500, "cannot read build")
		return
	}
	writeJSON(w, 200, j)
}

type transferWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *transferWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *transferWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (a *Service) fileHTTP(w http.ResponseWriter, r *http.Request, name string) {
	id := r.PathValue("id")
	if !idRE.MatchString(id) {
		apiError(w, 404, "build not found")
		return
	}
	a.files.RLock()
	defer a.files.RUnlock()
	j, err := a.s.get(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		apiError(w, 404, "build not found")
		return
	}
	if err != nil {
		apiError(w, 500, "cannot read build")
		return
	}
	if j.Status == "expired" {
		apiError(w, 410, "build files have expired")
		return
	}
	if name == "result.apk" && j.Status != "succeeded" {
		apiError(w, 409, "APK is not ready")
		return
	}
	f, err := regularFile(filepath.Join(a.c.DataDir, "jobs", id, name))
	if errors.Is(err, os.ErrNotExist) {
		apiError(w, 404, "file not available")
		return
	}
	if err != nil {
		apiError(w, 500, "cannot read file")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		apiError(w, 500, "cannot read file")
		return
	}
	if name == "result.apk" {
		var result BuildResult
		if err = json.Unmarshal(j.Result, &result); err != nil {
			apiError(w, 500, "invalid stored build result")
			return
		}
		w.Header().Set("Content-Type", "application/vnd.android.package-archive")
		w.Header().Set("Content-Disposition", `attachment; filename="`+id+`.apk"`)
		w.Header().Set("ETag", `"`+result.SHA256+`"`)
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	tw := &transferWriter{ResponseWriter: w}
	http.ServeContent(tw, r, name, st.ModTime(), f)
	if r.Method == http.MethodGet && (tw.status == 200 || tw.status == 206) && tw.bytes > 0 {
		if err = a.s.fetched(id); err != nil {
			slog.Error("record file fetch", "id", id, "error", err)
		}
	}
}
