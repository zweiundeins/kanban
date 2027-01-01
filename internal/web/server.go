// Package web is the HTTP side: pages, the live stream, and the actions,
// which only ever answer 204 (what they did reaches the page through its
// stream).
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zweiundeins/lith/datastar"
	"github.com/zweiundeins/lith/edge"
	lithlive "github.com/zweiundeins/lith/live"
	"github.com/zweiundeins/lith/sse"

	"kanban/internal/app"
	"kanban/internal/live"
	"kanban/internal/views"
)

// Server holds everything the handlers need.
type Server struct {
	App     *app.App
	Hub     *lithlive.Hub
	Seats   *live.Seats
	Render  *Renderer
	Static  *edge.Static
	Log     *slog.Logger
	Secure  bool           // cookies only over HTTPS, HSTS
	Origins []string       // allowed Origin values besides the request's own host
	Actions int            // actions a user may send per 10 s (0: no limit)
	Busy    *edge.InFlight // caps the requests open at once (nil: none)
	Started time.Time

	streams  sessionStreams
	loginRL  *edge.Limiter
	actionRL *edge.Limiter
	assets   string // the version of the page's scripts and stylesheet
}

// NewStatic serves the files of fsys under /static/, and lith's Datastar
// build as views.DatastarJS: Starbase's components in fsys are of the same
// build (web/static/vendor/VERSION).
func NewStatic(fsys fs.FS) (*edge.Static, error) {
	static, err := edge.NewStatic(fsys, staticPrefix)
	if err != nil {
		return nil, err
	}
	static.Add(views.DatastarJS, datastar.JS())
	return static, nil
}

const (
	sessionCookie = "kanban_session"
	csrfCookie    = "kanban_csrf"
)

type ctxKey int

const (
	userKey ctxKey = iota + 1
	sessionTagKey
)

func userOf(r *http.Request) *app.User {
	u, _ := r.Context().Value(userKey).(*app.User)
	return u
}

// tabOf is the page's tab id within the request's session, so that two
// sessions of one account that send the same id share no stream or outbox.
func tabOf(r *http.Request, tab string) string {
	tag, _ := r.Context().Value(sessionTagKey).(string)
	return tag + "." + tab
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

var tabRe = regexp.MustCompile(`^[A-Za-z0-9_-]{16,40}$`)

const staticPrefix = "/static/"

// Handler returns the routes with their middleware. version is the build's,
// which /healthz names.
func (s *Server) Handler(version string) http.Handler {
	s.loginRL = edge.NewLimiter(10.0/60, 10)
	if s.Actions > 0 {
		s.actionRL = edge.NewLimiter(float64(s.Actions)/10, s.Actions)
	}
	s.assets = s.assetsVersion()

	mux := http.NewServeMux()
	mux.Handle("GET "+staticPrefix, quiet(s.Static))
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /{$}", s.page(s.home))
	mux.HandleFunc("GET /boards/{b}", s.page(s.boardPage))
	mux.HandleFunc("GET /boards/{b}/cards/{c}", s.page(s.boardPage))
	mux.HandleFunc("GET /boards/{b}/cards/{c}/comments", s.page(s.commentsPage))
	mux.HandleFunc("GET /boards/{b}/live", s.stream)

	// Commands about the board: written by the single writer, 204.
	act := func(pattern string, do actionFunc) { mux.HandleFunc("POST "+pattern, s.action(do)) }
	act("/boards/{b}/lists", s.createList)
	act("/boards/{b}/lists/{l}/rename", s.renameList)
	act("/boards/{b}/lists/{l}/move", s.moveList)
	act("/boards/{b}/lists/{l}/archive", s.archiveList)
	act("/boards/{b}/cards", s.createCard)
	act("/boards/{b}/cards/{c}/move", s.moveCard)
	act("/boards/{b}/cards/{c}/rename", s.renameCard)
	act("/boards/{b}/cards/{c}/archive", s.archiveCard)
	act("/boards/{b}/cards/{c}/description", s.setDescription)
	act("/boards/{b}/cards/{c}/due", s.setDue)
	act("/boards/{b}/cards/{c}/due-done", s.setDueDone)
	act("/boards/{b}/cards/{c}/labels/new", s.createLabel)
	act("/boards/{b}/cards/{c}/labels/{label}", s.setLabel)
	act("/boards/{b}/cards/{c}/comments", s.addComment)
	act("/boards/{b}/comments/{id}/delete", s.deleteComment)
	// Commands about this tab's view: 204 as well.
	mux.HandleFunc("POST /boards/{b}/open", s.ui(s.openCard))
	mux.HandleFunc("POST /boards/{b}/toasts/dismiss", s.ui(s.dismissToast))

	h := s.session(mux)
	h = edge.CSRF{Origins: s.Origins, Datastar: []string{"POST /boards/"}}.Handler(h)
	h = edge.SecurityHeaders{
		CSP:      s.policy(),
		HSTS:     s.Secure,
		Referrer: "same-origin",
		Extra:    map[string]string{"Permissions-Policy": "camera=(), microphone=(), geolocation=()"},
	}.Handler(h)
	h = edge.Compress(h)
	h = edge.Recover(s.Log, h)
	h = edge.LogRequests(s.Log, h)
	if s.Busy != nil {
		h = s.Busy.Handler(h) // outermost, but for the probes
	}

	// The probes skip the edge: no session lookup, no log line.
	ready := &edge.Ready{Log: s.Log}
	ready.Add("database", func(ctx context.Context) error {
		var one int
		return s.App.DB.R.QueryRowContext(ctx, "SELECT 1").Scan(&one)
	})
	ready.Add("static", s.Static.Warmed)
	probes := http.NewServeMux()
	probes.Handle("GET /healthz", edge.Health(version))
	probes.Handle("GET /readyz", ready)
	probes.Handle("/", h)
	return probes
}

// quiet logs h's requests at Debug: static files and the stats.
func quiet(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		edge.Quiet(r)
		h.ServeHTTP(w, r)
	})
}

// assetsVersion names the page's scripts and stylesheet: a page that a
// former build rendered with others needs a reload (refresh).
func (s *Server) assetsVersion() string {
	return s.Static.Version(append([]string{"app.css", views.DatastarJS}, boardModules...)...)
}

// policy is the content security policy: Datastar evaluates expressions
// (unsafe-eval); the two inline scripts are allowed by their hashes.
func (s *Server) policy() edge.CSP {
	hash := func(body string) string {
		h := sha256.Sum256([]byte(body))
		return "'sha256-" + base64.StdEncoding.EncodeToString(h[:]) + "'"
	}
	return edge.CSP{
		"default-src":     {"'self'"},
		"script-src":      {"'self'", "'unsafe-eval'", hash(views.ImportMap(s.Static.URL(views.DatastarJS))), hash(views.SpeculationRules)},
		"style-src":       {"'self'", "'unsafe-inline'"},
		"img-src":         {"'self'", "data:"},
		"connect-src":     {"'self'"},
		"form-action":     {"'self'"},
		"frame-ancestors": {"'none'"},
		"base-uri":        {"'none'"},
		"object-src":      {"'none'"},
	}
}

// session puts the logged-in user (if any) into the request's context.
func (s *Server) session(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, staticPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		if c, err := r.Cookie(sessionCookie); err == nil {
			if u, err := s.App.Session(r.Context(), c.Value); err == nil {
				h := sha256.Sum256([]byte(c.Value))
				ctx := context.WithValue(r.Context(), userKey, &u)
				r = r.WithContext(context.WithValue(ctx, sessionTagKey, hex.EncodeToString(h[:8])))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Stats is what the load test and the benchmarks read of the server's
// state, served on the metrics listener only. Liveness is /healthz,
// readiness /readyz.
func (s *Server) Stats(w http.ResponseWriter, r *http.Request) {
	var one int
	err := s.App.DB.R.QueryRowContext(r.Context(), "SELECT 1").Scan(&one)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	ws, ls, cards, rs := s.App.DB.W.Stats(), s.Hub.Stats(), s.Render.cards.Stats(), s.App.DB.R.Stats()
	body := map[string]any{
		"ok":         err == nil,
		"memory":     map[string]uint64{"heap_alloc": ms.HeapAlloc, "heap_sys": ms.HeapSys, "sys": ms.Sys, "gc_cycles": uint64(ms.NumGC), "total_alloc": ms.TotalAlloc},
		"process":    process(),
		"goroutines": runtime.NumGoroutine(),
		"build":      s.Hub.Build(),
		"uptime_s":   int(time.Since(s.Started).Seconds()),
		"writer": map[string]any{
			"commands": ws.Commands, "batches": ws.Batches, "failed": ws.Failures, "max_batch": ws.MaxBatch,
			"queue_depth": ws.Queue, "commit_nanos": ws.Busy.Nanoseconds(), "p99_commit_ms": float64(ws.P99Commit.Microseconds()) / 1000,
		},
		"live": map[string]any{
			"streams": ls.Streams, "views": ls.Views, "ticks": ls.Ticks, "view_renders": ls.Renders, "overruns": ls.Overruns,
			"renders": s.Render.renders.Load(), "render_nanos": s.Render.renderNanos.Load(),
			"frames_sent": ls.FramesSent, "frames_skipped": ls.FramesDropped,
		},
		"card_cache": map[string]any{"hits": cards.Hits, "misses": cards.Misses, "entries": cards.Entries, "bytes": cards.Bytes},
		"read_pool":  map[string]any{"size": rs.MaxOpenConnections, "in_use": rs.InUse, "waits": rs.WaitCount, "wait_nanos": rs.WaitDuration.Nanoseconds()},
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(body)
}

func pathID(r *http.Request, name string) int64 {
	n, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

var errBadRequest = errors.New("bad request")

// sessionStreams are the open streams of each session, by its tag, so that
// signing out ends them: a stream checks the session only when it opens.
type sessionStreams struct {
	mu   sync.Mutex
	n    int64
	open map[string]map[int64]sessionStream
}

type sessionStream struct {
	id     string // the stream's live.Spec.ID
	cancel context.CancelFunc
}

// add keeps the stream under the session's tag until remove is called.
func (ss *sessionStreams) add(tag string, st sessionStream) (remove func()) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.open == nil {
		ss.open = map[string]map[int64]sessionStream{}
	}
	if ss.open[tag] == nil {
		ss.open[tag] = map[int64]sessionStream{}
	}
	ss.n++
	n := ss.n
	ss.open[tag][n] = st
	return func() {
		ss.mu.Lock()
		defer ss.mu.Unlock()
		delete(ss.open[tag], n)
		if len(ss.open[tag]) == 0 {
			delete(ss.open, tag)
		}
	}
}

// signedOut takes a page to the login form (views.SignedOutSignal).
var signedOut = sse.PatchSignals([]byte(`{"`+views.SignedOutSignal+`":true}`), false)

// endSession sends the session's open streams to the login form and ends
// them a second later, whether the page went or not.
func (s *Server) endSession(tag string) {
	s.streams.mu.Lock()
	defer s.streams.mu.Unlock()
	for _, st := range s.streams.open[tag] {
		s.Hub.Notify(st.id, "signed-out", signedOut)
		time.AfterFunc(time.Second, st.cancel)
	}
}
