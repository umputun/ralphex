package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/umputun/ralphex/pkg/plan"
)

//go:embed templates static
var embeddedFS embed.FS

// ServerConfig holds configuration for the web server.
type ServerConfig struct {
	Port      int    // port to listen on
	Host      string // host/IP to bind to (default "127.0.0.1")
	PlanName  string // plan name to display in dashboard
	Branch    string // git branch name
	RunParams string // formatted run parameters (executor/models) to display in dashboard
	PlanFile  string // path to plan file for /api/plan endpoint
}

// host returns the bind address, defaulting to "127.0.0.1" if not set.
func (c ServerConfig) host() string {
	if c.Host != "" {
		return c.Host
	}
	return "127.0.0.1"
}

// Server provides HTTP server for the real-time dashboard.
type Server struct {
	cfg             ServerConfig
	session         *Session        // used for single-session mode (direct execution)
	sm              *SessionManager // used for multi-session mode (dashboard)
	srv             *http.Server
	tmpl            *template.Template
	sseWriteTimeout time.Duration // per-write deadline for SSE subscribers
}

// NewServer creates a new web server for single-session mode (direct execution).
// returns an error if the embedded template fails to parse.
func NewServer(cfg ServerConfig, session *Session) (*Server, error) {
	tmpl, err := template.ParseFS(embeddedFS, "templates/base.html")
	if err != nil {
		return nil, fmt.Errorf("parse template: %w", err)
	}

	return &Server{
		cfg:             cfg,
		session:         session,
		tmpl:            tmpl,
		sseWriteTimeout: defaultSSEWriteTimeout,
	}, nil
}

// NewServerWithSessions creates a new web server for multi-session mode (dashboard).
// returns an error if the embedded template fails to parse.
func NewServerWithSessions(cfg ServerConfig, sm *SessionManager) (*Server, error) {
	tmpl, err := template.ParseFS(embeddedFS, "templates/base.html")
	if err != nil {
		return nil, fmt.Errorf("parse template: %w", err)
	}

	return &Server{
		cfg:             cfg,
		sm:              sm,
		tmpl:            tmpl,
		sseWriteTimeout: defaultSSEWriteTimeout,
	}, nil
}

// Start begins listening for HTTP requests.
// blocks until the server is stopped or an error occurs.
func (s *Server) Start(ctx context.Context) error {
	mux := http.NewServeMux()

	// register routes
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/events", s.handleEvents)
	mux.HandleFunc("/api/plan", s.handlePlan)
	mux.HandleFunc("/api/sessions", s.handleSessions)

	// static files
	staticFS, err := fs.Sub(embeddedFS, "static")
	if err != nil {
		return fmt.Errorf("static filesystem: %w", err)
	}
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	s.srv = &http.Server{
		Addr:              net.JoinHostPort(s.cfg.host(), strconv.Itoa(s.cfg.Port)),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// start shutdown listener
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(shutdownCtx)
	}()

	err = s.srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return fmt.Errorf("http server: %w", err)
}

// Stop gracefully shuts down the server.
func (s *Server) Stop() error {
	if s.srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("shutdown server: %w", err)
	}
	return nil
}

// Session returns the server's session (for single-session mode).
func (s *Server) Session() *Session {
	return s.session
}

// templateData holds data for the dashboard template.
type templateData struct {
	PlanName  string
	Branch    string
	RunParams string
}

// FormatRunParams builds the display string for user-set run parameters,
// e.g. "codex · task gpt-5.5:high · review gpt-5.5:low". empty fields are
// skipped; returns "" when no parameters were set.
func FormatRunParams(executor, planModel, taskModel, reviewModel string) string {
	parts := make([]string, 0, 4)
	if executor != "" {
		parts = append(parts, executor)
	}
	if planModel != "" {
		parts = append(parts, "plan "+planModel)
	}
	if taskModel != "" {
		parts = append(parts, "task "+taskModel)
	}
	if reviewModel != "" {
		parts = append(parts, "review "+reviewModel)
	}
	return strings.Join(parts, " · ")
}

// handleIndex serves the main dashboard page.
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	data := templateData{
		PlanName:  s.cfg.PlanName,
		Branch:    s.cfg.Branch,
		RunParams: s.cfg.RunParams,
	}

	if err := s.tmpl.Execute(w, data); err != nil {
		log.Printf("[ERROR] template execution: %v", err)
		http.Error(w, "template execution error", http.StatusInternalServerError)
		return
	}
}

// handlePlan serves the parsed plan as JSON.
// in single-session mode, uses the server's configured plan file.
// in multi-session mode, accepts ?session=<id> to load plan from session metadata.
func (s *Server) handlePlan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sessionID := r.URL.Query().Get("session")

	// multi-session mode with session ID
	if s.sm != nil && sessionID != "" {
		s.handleSessionPlan(w, sessionID)
		return
	}

	// single-session mode - load plan from disk
	if s.cfg.PlanFile == "" {
		http.Error(w, "no plan file configured", http.StatusNotFound)
		return
	}

	p, err := s.loadPlan()
	if err != nil {
		log.Printf("[WARN] failed to load plan file %s: %v", s.cfg.PlanFile, err)
		http.Error(w, "unable to load plan", http.StatusInternalServerError)
		return
	}

	s.writePlanJSON(w, p)
}

// handleSessionPlan handles plan requests for a specific session in multi-session mode.
func (s *Server) handleSessionPlan(w http.ResponseWriter, sessionID string) {
	session := s.sm.Get(sessionID)
	if session == nil {
		http.Error(w, "session not found: "+sessionID, http.StatusNotFound)
		return
	}

	meta := session.GetMetadata()
	if meta.PlanPath == "" {
		http.Error(w, "no plan file for session", http.StatusNotFound)
		return
	}

	sessionDir := projectDir(session.Path)

	// a worktree run ticks its own copy of the plan, so serve that while the worktree exists.
	// only a missing copy falls through to the recorded path: any other error means the live
	// plan is there but unreadable, and answering with the stale main copy would hide it.
	if meta.WorktreePlanPath != "" {
		p, err := loadSessionPlan(meta.WorktreePlanPath, sessionDir)
		switch {
		case err == nil:
			s.writePlanJSON(w, p)
			return
		case !errors.Is(err, fs.ErrNotExist):
			log.Printf("[WARN] failed to load worktree plan file %s: %v", meta.WorktreePlanPath, err)
			http.Error(w, "unable to load plan", http.StatusInternalServerError)
			return
		}
	}

	p, err := loadSessionPlan(meta.PlanPath, sessionDir)
	if err != nil {
		log.Printf("[WARN] failed to load plan file %s: %v", meta.PlanPath, err)
		http.Error(w, "unable to load plan", http.StatusInternalServerError)
		return
	}

	s.writePlanJSON(w, p)
}

func (s *Server) writePlanJSON(w http.ResponseWriter, p *plan.Plan) {
	data, err := p.JSON()
	if err != nil {
		log.Printf("[WARN] failed to encode plan: %v", err)
		http.Error(w, "unable to encode plan", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// loadPlan loads a plan from disk (with completed/ fallback).
func (s *Server) loadPlan() (*plan.Plan, error) {
	return loadPlanWithFallback(s.cfg.PlanFile)
}

// defaultSSEWriteTimeout bounds each write to an SSE subscriber. go-sse's Joe writes every
// event to each subscriber from one loop, so a client that stops reading stalls the loop and
// every later Publish waits on it. When the deadline expires the write fails, Joe drops the
// subscriber, and the dashboard reconnects with a fresh EventSource that requests all retained
// events. Each stalled subscriber can add a timeout to the wait because Joe visits subscribers
// serially.
const defaultSSEWriteTimeout = 10 * time.Second

// sseClientWriter sets a deadline on each write and flush so a stalled subscriber cannot hold
// Joe's loop indefinitely.
type sseClientWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

// Write sets the deadline, then writes through to the underlying writer.
func (w *sseClientWriter) Write(p []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(time.Now().Add(w.timeout))
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		return n, fmt.Errorf("write sse event: %w", err)
	}
	return n, nil
}

// Flush sets the deadline, then flushes the underlying writer if it supports it.
func (w *sseClientWriter) Flush() {
	_ = w.FlushError()
}

// FlushError sets the deadline and reports a flush error, so go-sse keeps
// seeing the underlying writer's FlushError instead of only http.Flusher.
func (w *sseClientWriter) FlushError() error {
	_ = w.rc.SetWriteDeadline(time.Now().Add(w.timeout))
	if f, ok := w.ResponseWriter.(interface{ FlushError() error }); ok {
		if err := f.FlushError(); err != nil {
			return fmt.Errorf("flush sse event: %w", err)
		}
		return nil
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// sseWriter bounds SSE writes when w supports flushing. A writer that supports
// neither http.Flusher nor FlushError is passed through untouched, so go-sse
// rejects it with the same "unsupported" error as before.
func (s *Server) sseWriter(w http.ResponseWriter) http.ResponseWriter {
	_, flusher := w.(http.Flusher)
	_, flusherError := w.(interface{ FlushError() error })
	if !flusher && !flusherError {
		return w
	}
	timeout := s.sseWriteTimeout
	if timeout <= 0 {
		timeout = defaultSSEWriteTimeout
	}
	return &sseClientWriter{
		ResponseWriter: w,
		rc:             http.NewResponseController(w),
		timeout:        timeout,
	}
}

// handleEvents serves the SSE stream.
// in multi-session mode, accepts ?session=<id> query parameter.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("session")
	log.Printf("[SSE] connection request: session=%s", sessionID)

	// get session for SSE handling
	session, err := s.getSession(r)
	if err != nil {
		log.Printf("[SSE] session not found: %s - %v", sessionID, err)
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	// delegate to go-sse Server which handles:
	// - SSE protocol (headers, event formatting)
	// - Connection management
	// - History replay via FiniteReplayer
	// - Graceful disconnection
	// the writer's deadline bounds how long a client that stops reading can block the publisher.
	session.SSE.ServeHTTP(s.sseWriter(w), r)
	log.Printf("[SSE] connection closed: session=%s", sessionID)
}

// getSession returns the session for the request.
// in single-session mode, returns the server's session.
// in multi-session mode, looks up the session by ID from query parameter.
func (s *Server) getSession(r *http.Request) (*Session, error) {
	sessionID := r.URL.Query().Get("session")

	// single-session mode (no session manager or no session ID)
	if s.sm == nil || sessionID == "" {
		if s.session == nil {
			return nil, errors.New("no session specified")
		}
		return s.session, nil
	}

	// multi-session mode - look up session
	session := s.sm.Get(sessionID)
	if session == nil {
		log.Printf("[SSE] session lookup failed: %s (not in manager)", sessionID)
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}

	return session, nil
}

// SessionInfo represents session data for the API response.
type SessionInfo struct {
	ID    string       `json:"id"`
	State SessionState `json:"state"`
	// dir is the short display name for the project (last path segment of session directory).
	Dir string `json:"dir"`
	// DirPath is the full filesystem path to the session directory (used for grouping and copy-to-clipboard).
	DirPath  string `json:"dirPath,omitempty"`
	PlanPath string `json:"planPath,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Mode     string `json:"mode,omitempty"`
	// RunParams is the formatted user-set run parameters (executor/models) for header display.
	RunParams    string     `json:"runParams,omitempty"`
	StartTime    time.Time  `json:"startTime"`
	LastModified time.Time  `json:"lastModified"`
	DiffStats    *DiffStats `json:"diffStats,omitempty"`
}

// handleSessions returns a list of all discovered sessions.
func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// single-session mode - return empty list
	if s.sm == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
		return
	}

	sessions := s.sm.All()

	// sort by last modified (most recent first)
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].GetLastModified().After(sessions[j].GetLastModified())
	})

	// convert to API response format
	infos := make([]SessionInfo, 0, len(sessions))
	for _, session := range sessions {
		meta := session.GetMetadata()
		var dirPath string
		if absPath, err := filepath.Abs(session.Path); err == nil {
			dirPath = projectDir(absPath)
		} else {
			dirPath = projectDir(session.Path)
			if dirPath == "." || dirPath == ".." {
				dirPath = ""
			}
		}
		infos = append(infos, SessionInfo{
			ID:           session.ID,
			State:        session.GetState(),
			Dir:          extractProjectDir(session.Path),
			DirPath:      dirPath,
			PlanPath:     meta.PlanPath,
			Branch:       meta.Branch,
			Mode:         meta.Mode,
			RunParams:    FormatRunParams(meta.Executor, meta.PlanModel, meta.TaskModel, meta.ReviewModel),
			StartTime:    meta.StartTime,
			LastModified: session.GetLastModified(),
			DiffStats:    session.GetDiffStats(),
		})
	}

	data, err := json.Marshal(infos)
	if err != nil {
		log.Printf("[WARN] failed to encode sessions: %v", err)
		http.Error(w, "unable to encode sessions", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// projectDir returns the project a progress file belongs to. progress files live in
// <root>/.ralphex/progress since #449 and directly in <root> for a session written before
// that move, so the file's own directory is the project only in the old layout.
func projectDir(path string) string {
	dir := filepath.Dir(path)
	if filepath.Base(dir) == "progress" {
		if parent := filepath.Dir(dir); filepath.Base(parent) == ".ralphex" {
			return filepath.Dir(parent)
		}
	}
	return dir
}

// extractProjectDir extracts project directory name from session path.
// handles edge cases where path has no meaningful parent directory.
func extractProjectDir(path string) string {
	dir := projectDir(path)
	name := filepath.Base(dir)

	// handle edge cases: root paths, current directory, relative paths
	if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
		return "Unknown"
	}
	return name
}
