// Package web serves the UI, the JSON API, the noVNC WebSocket and the MCP endpoint.
//
// Two identities exist: the owner (password login, session cookie, all
// actions) and agents (bearer token, no stop-clear, no glkvm attach/confirm,
// no viewer WebSocket).
package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/jmiller0/amt-kvm-console/internal/broker"
)

const (
	cookieName  = "akc_session"
	sessionLife = 12 * time.Hour
	csrfHeader  = "X-AKC"
)

// Server is the HTTP front end.
type Server struct {
	b             *broker.Broker
	adminPassword string
	agentToken    string
	static        fs.FS
	version       string

	mu       sync.Mutex
	sessions map[string]time.Time
}

// New builds the server. static holds index.html, login.html and assets.
func New(b *broker.Broker, adminPassword, agentToken string, static fs.FS, version string) *Server {
	return &Server{b: b, adminPassword: adminPassword, agentToken: agentToken, static: static,
		version: version, sessions: map[string]time.Time{}}
}

type ctxKey struct{}

func actorFrom(r *http.Request) broker.Actor {
	a, _ := r.Context().Value(ctxKey{}).(broker.Actor)
	return a
}

var agentNameRE = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

// identify returns the caller's identity or false.
func (s *Server) identify(r *http.Request) (broker.Actor, bool) {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		tok := strings.TrimPrefix(h, "Bearer ")
		if subtle.ConstantTimeCompare([]byte(tok), []byte(s.agentToken)) == 1 {
			name := agentNameRE.ReplaceAllString(r.Header.Get("X-Agent-Name"), "")
			if name == "" {
				name = "agent"
			}
			if len(name) > 40 {
				name = name[:40]
			}
			return broker.Actor{Kind: "agent", ID: name}, true
		}
		return broker.Actor{}, false
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return broker.Actor{}, false
	}
	s.mu.Lock()
	exp, ok := s.sessions[c.Value]
	if ok && time.Now().After(exp) {
		delete(s.sessions, c.Value)
		ok = false
	}
	s.mu.Unlock()
	if !ok {
		return broker.Actor{}, false
	}
	// Each browser tab names itself with a viewer id so control is per tab.
	viewer := agentNameRE.ReplaceAllString(r.Header.Get("X-Viewer"), "")
	if viewer == "" {
		viewer = agentNameRE.ReplaceAllString(r.URL.Query().Get("viewer"), "")
	}
	if len(viewer) > 40 {
		viewer = viewer[:40]
	}
	if viewer == "" {
		viewer = "owner"
	}
	return broker.Actor{Kind: "owner", ID: viewer}, true
}

// auth wraps h. ownerOnly rejects agents; owner POSTs need the CSRF header.
func (s *Server) auth(ownerOnly bool, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := s.identify(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, errors.New("not authenticated"))
			return
		}
		if ownerOnly && !a.Owner() {
			s.b.Audit().Add(a.String(), r.PathValue("host"), r.Method+" "+r.URL.Path, "", "denied: owner only")
			writeErr(w, http.StatusForbidden, broker.ErrOwnerOnly)
			return
		}
		if a.Owner() && r.Method != http.MethodGet && r.Header.Get(csrfHeader) != "1" {
			writeErr(w, http.StatusForbidden, errors.New("missing "+csrfHeader+" header"))
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, a)))
	}
}

// Handler returns the full route table.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /{$}", s.index)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(s.static)))

	mux.HandleFunc("GET /api/state", s.auth(false, s.state))
	mux.HandleFunc("GET /api/audit", s.auth(false, s.auditList))
	mux.HandleFunc("GET /api/hosts/{host}/screenshot", s.auth(false, s.screenshot))
	mux.HandleFunc("GET /api/hosts/{host}/power", s.auth(false, s.powerStatus))
	mux.HandleFunc("POST /api/hosts/{host}/power", s.auth(false, s.power))
	mux.HandleFunc("POST /api/hosts/{host}/input", s.auth(false, s.input))
	mux.HandleFunc("POST /api/hosts/{host}/control", s.auth(false, s.control))
	mux.HandleFunc("POST /api/stop", s.auth(false, s.stop))
	mux.HandleFunc("POST /api/stop/clear", s.auth(true, s.clearStop))
	mux.HandleFunc("POST /api/glkvm/attach", s.auth(true, s.glkvmAttach))
	mux.HandleFunc("POST /api/glkvm/confirm", s.auth(true, s.glkvmConfirm))
	mux.HandleFunc("GET /ws/vnc/{host}", s.auth(true, s.vnc))
	mux.Handle("/mcp", s.mcpHandler())
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; connect-src 'self'; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		h.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------- login

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	serveFile(w, r, s.static, "login.html")
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	if a, ok := s.identify(r); !ok || !a.Owner() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	serveFile(w, r, s.static, "index.html")
}

func serveFile(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

var loginLimiter = struct {
	sync.Mutex
	last time.Time
}{}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	pw := r.FormValue("password")
	if subtle.ConstantTimeCompare([]byte(pw), []byte(s.adminPassword)) != 1 {
		// Serialize and slow failures: one guess per second at most.
		loginLimiter.Lock()
		if d := time.Second - time.Since(loginLimiter.last); d > 0 {
			time.Sleep(d)
		}
		loginLimiter.last = time.Now()
		loginLimiter.Unlock()
		s.b.Audit().Add("login:"+clientIP(r), "", "login", "", "denied")
		http.Redirect(w, r, "/login?failed=1", http.StatusSeeOther)
		return
	}
	tok := make([]byte, 32)
	rand.Read(tok)
	id := hex.EncodeToString(tok)
	s.mu.Lock()
	s.sessions[id] = time.Now().Add(sessionLife)
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: id, Path: "/", HttpOnly: true,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https", SameSite: http.SameSiteStrictMode,
		MaxAge: int(sessionLife.Seconds())})
	s.b.Audit().Add("owner", "", "login", clientIP(r), "ok")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func clientIP(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		return strings.TrimSpace(strings.Split(f, ",")[0])
	}
	return r.RemoteAddr
}

// ---------------------------------------------------------------- JSON API

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, broker.ErrNoHost):
		return http.StatusNotFound
	case errors.Is(err, broker.ErrOwnerOnly):
		return http.StatusForbidden
	case errors.Is(err, broker.ErrStopped), errors.Is(err, broker.ErrOwnerControl), errors.Is(err, broker.ErrNotControl),
		errors.Is(err, broker.ErrUnconfirmed):
		return http.StatusConflict
	case errors.Is(err, broker.ErrNoConsole), errors.Is(err, broker.ErrNoPower):
		return http.StatusUnprocessableEntity
	}
	if strings.Contains(err.Error(), "has control") || strings.Contains(err.Error(), "abandoned") {
		return http.StatusConflict
	}
	return http.StatusBadGateway
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return false
	}
	return true
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	st := s.b.State()
	writeJSON(w, http.StatusOK, struct {
		broker.State
		You     broker.Actor `json:"you"`
		Version string       `json:"version"`
	}{st, actorFrom(r), s.version})
}

func (s *Server) auditList(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 {
		n = 100
	}
	writeJSON(w, http.StatusOK, s.b.Audit().Recent(n))
}

func (s *Server) screenshot(w http.ResponseWriter, r *http.Request) {
	png, _, _, err := s.b.Screenshot(r.Context(), r.PathValue("host"), actorFrom(r))
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(png)
}

func (s *Server) powerStatus(w http.ResponseWriter, r *http.Request) {
	state, name, err := s.b.PowerStatus(r.Context(), r.PathValue("host"))
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"host": r.PathValue("host"), "power_state": state, "power": name})
}

type powerReq struct {
	Action  string `json:"action"`
	Confirm bool   `json:"confirm"`
}

func (s *Server) power(w http.ResponseWriter, r *http.Request) {
	var req powerReq
	if !decode(w, r, &req) {
		return
	}
	if !req.Confirm {
		writeErr(w, http.StatusBadRequest, errors.New(`power actions change the host's state; send "confirm": true`))
		return
	}
	if err := s.b.Power(r.Context(), r.PathValue("host"), actorFrom(r), req.Action); err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": req.Action + " accepted"})
}

type inputReq struct {
	Action string   `json:"action"` // key, combo, type, click, move
	Key    string   `json:"key,omitempty"`
	Count  int      `json:"count,omitempty"`
	Keys   []string `json:"keys,omitempty"`
	Text   string   `json:"text,omitempty"`
	X      int      `json:"x,omitempty"`
	Y      int      `json:"y,omitempty"`
	Button int      `json:"button,omitempty"`
}

func (s *Server) input(w http.ResponseWriter, r *http.Request) {
	var req inputReq
	if !decode(w, r, &req) {
		return
	}
	host, a := r.PathValue("host"), actorFrom(r)
	var err error
	switch req.Action {
	case "key":
		err = s.b.Key(r.Context(), host, a, req.Key, req.Count)
	case "combo":
		err = s.b.Combo(r.Context(), host, a, req.Keys)
	case "type":
		err = s.b.Type(r.Context(), host, a, req.Text)
	case "click":
		if req.Button == 0 {
			req.Button = 1
		}
		err = s.b.Click(r.Context(), host, a, req.X, req.Y, req.Button)
	case "move":
		err = s.b.Move(r.Context(), host, a, req.X, req.Y)
	default:
		err = errors.New("action must be key, combo, type, click or move")
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "ok"})
}

func (s *Server) control(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"` // take, release
	}
	if !decode(w, r, &req) {
		return
	}
	var err error
	switch req.Action {
	case "take":
		err = s.b.TakeControl(r.PathValue("host"), actorFrom(r))
	case "release":
		err = s.b.ReleaseControl(r.PathValue("host"), actorFrom(r))
	default:
		writeErr(w, http.StatusBadRequest, errors.New("action must be take or release"))
		return
	}
	if err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "ok"})
}

func (s *Server) stop(w http.ResponseWriter, r *http.Request) {
	s.b.Stop(actorFrom(r))
	writeJSON(w, http.StatusOK, map[string]string{"result": "emergency stop engaged"})
}

func (s *Server) clearStop(w http.ResponseWriter, r *http.Request) {
	if err := s.b.ClearStop(actorFrom(r)); err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "emergency stop cleared"})
}

func (s *Server) glkvmAttach(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Host string `json:"host"`
	}
	if !decode(w, r, &req) {
		return
	}
	if err := s.b.AttachGLKVM(req.Host, actorFrom(r)); err != nil {
		writeErr(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "attached, unconfirmed: check the screen, then confirm"})
}

func (s *Server) glkvmConfirm(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Host string `json:"host"`
	}
	if !decode(w, r, &req) {
		return
	}
	if err := s.b.ConfirmGLKVM(req.Host, actorFrom(r)); err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"result": "confirmed; input enabled"})
}

// ---------------------------------------------------------------- noVNC

var upgrader = websocket.Upgrader{
	ReadBufferSize:  64 << 10,
	WriteBufferSize: 256 << 10,
	Subprotocols:    []string{"binary"},
	CheckOrigin: func(r *http.Request) bool {
		o := r.Header.Get("Origin")
		if o == "" {
			return false
		}
		u, err := url.Parse(o)
		return err == nil && u.Host == r.Host
	},
}

// wsConn adapts a WebSocket to the byte stream rfb.Serve expects.
type wsConn struct {
	ws  *websocket.Conn
	cur io.Reader
	wmu sync.Mutex
}

func (c *wsConn) Read(p []byte) (int, error) {
	for {
		if c.cur != nil {
			n, err := c.cur.Read(p)
			if err == io.EOF {
				c.cur = nil
				if n > 0 {
					return n, nil
				}
				continue
			}
			return n, err
		}
		_, r, err := c.ws.NextReader()
		if err != nil {
			return 0, err
		}
		c.cur = r
	}
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *Server) vnc(w http.ResponseWriter, r *http.Request) {
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(1 << 20)
	host, a := r.PathValue("host"), actorFrom(r)
	err = s.b.ServeViewer(r.Context(), host, a, &wsConn{ws: ws})
	if err != nil && !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
		slog.Info("viewer ended", "host", host, "viewer", a.ID, "err", err)
		msg := err.Error()
		if len(msg) > 120 {
			msg = msg[:120]
		}
		ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4000, msg), time.Now().Add(time.Second))
	}
}
