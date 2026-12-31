package gateway

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	model "github.com/ekotlikoff/gochess/internal/model"
	matchserver "github.com/ekotlikoff/gochess/internal/server/backend/match"
	"github.com/gofrs/uuid"
	opentracing "github.com/opentracing/opentracing-go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	acceptableRequestPeriodMS   = 100
	maxBurstOfRequests          = 10
	maxTimeToWaitForRateLimiter = 2 * time.Second
	maxSessionBodyBytes         = 4096
	maxUsernameLen              = 64
)

var (
	sessionCache *TTLMap

	rateLimiter = make(chan time.Time, maxBurstOfRequests)

	//go:embed static
	webStaticFS embed.FS

	gatewayRateLimiterMetric = prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace: "gochess",
			Subsystem: "gateway",
			Name:      "rate_limiter_length",
			Help:      "Length of the rateLimiter channel.",
		},
		func() float64 {
			return float64(len(rateLimiter))
		},
	)

	gatewaySessionMetric = prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace: "gochess",
			Subsystem: "gateway",
			Name:      "session_count",
			Help:      "Total number of sessions in the cache.",
		},
		func() float64 {
			if sessionCache == nil {
				return 0
			}
			return float64(sessionCache.Len())
		},
	)

	gatewayResponseMetric = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "gochess",
			Subsystem: "gateway",
			Name:      "request_total",
			Help:      "Total number of requests serviced.",
		},
		[]string{"uri", "method", "status"},
	)

	gatewayResponseDurationMetric = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace: "gochess",
			Subsystem: "gateway",
			Name:      "request_duration",
			Help:      "Duration of requests serviced.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1,
				2.5, 5, 10},
		},
		[]string{"uri", "method", "status"},
	)
)

func init() {
	sessionCache = NewTTLMap(50, 1800, 10)
	prometheus.MustRegister(gatewayResponseMetric)
	prometheus.MustRegister(gatewayResponseDurationMetric)
	prometheus.MustRegister(gatewaySessionMetric)
	prometheus.MustRegister(gatewayRateLimiterMetric)
}

type (
	// Gateway is the server that serves static files and proxies to the different
	// backends
	Gateway struct {
		HTTPBackend *url.URL
		WSBackend   *url.URL
		BasePath    string
		Port        int
	}

	// Credentials for authentication
	Credentials struct {
		Username string
	}
)

// Serve static files and proxy to the different backends
func (gw *Gateway) Serve() {
	cleanupChan := make(chan struct{})
	setupRateLimiter(cleanupChan)
	httpBackendProxy := httputil.NewSingleHostReverseProxy(gw.HTTPBackend)
	wsBackendProxy := httputil.NewSingleHostReverseProxy(gw.WSBackend)
	bp := gw.BasePath
	if len(bp) > 0 && (bp[len(bp)-1:] == "/" || bp[0:1] != "/") {
		panic("Invalid gateway base path")
	}
	wsBackendProxy.ModifyResponse = func(res *http.Response) error {
		gatewayResponseMetric.WithLabelValues(
			bp+"/ws", res.Request.Method, res.Status).Inc()
		return nil
	}

	staticFS, err := fs.Sub(webStaticFS, "static")
	if err != nil {
		log.Fatal(err)
	}
	fileServer := http.FileServer(http.FS(staticFS))
	if bp != "" {
		fileServer = http.StripPrefix(bp, fileServer)
	}

	mux := http.NewServeMux()
	middleware := func(routeLabel string, handler http.Handler) http.HandlerFunc {
		return prometheusMiddleware(routeLabel, rateLimiterMiddleware(handler))
	}
	mux.Handle(bp+"/", middleware(bp+"/", fileServer))
	mux.Handle(bp+"/gochessclient.wasm", middleware(bp+"/gochessclient.wasm", http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.ServeFile(w, r, filepath.Join(os.Getenv("HOME"), "bin", "gochessclient.wasm"))
		})))
	mux.Handle(bp+"/session", middleware(bp+"/session", http.HandlerFunc(Session)))
	// HTTP backend proxying
	mux.Handle(bp+"/http/match", middleware(bp+"/http/match", httpBackendProxy))
	mux.Handle(bp+"/http/sync", middleware(bp+"/http/sync", httpBackendProxy))
	mux.Handle(bp+"/http/async", middleware(bp+"/http/async", httpBackendProxy))
	// Websocket backend proxying
	mux.Handle(bp+"/ws", wsBackendProxy)
	// Prometheus metrics endpoint
	mux.Handle(bp+"/metrics", middleware(bp+"/metrics", promhttp.Handler()))

	addr := "127.0.0.1:" + strconv.Itoa(gw.Port)
	log.Println("Gateway server listening on", addr, "...")
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("Gateway server error: %v", err)
	}
	close(cleanupChan)
}

func setupRateLimiter(cleanupChan chan struct{}) {
	for i := 0; i < maxBurstOfRequests; i++ {
		rateLimiter <- time.Now()
	}
	go func() {
		ticker := time.NewTicker(acceptableRequestPeriodMS * time.Millisecond)
		defer ticker.Stop()
		for t := range ticker.C {
			select {
			case rateLimiter <- t:
			case <-cleanupChan:
				return
			}
		}
	}()
}

// Session credit to https://www.sohamkamani.com/blog/2018/03/25/golang-session-authentication/
func Session(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		getSession(w, r)
	} else if r.Method == http.MethodPost {
		newSession(w, r)
	} else {
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func getSession(w http.ResponseWriter, r *http.Request) {
	tracer := opentracing.GlobalTracer()
	SessionSpan := tracer.StartSpan("GETSession")
	defer SessionSpan.Finish()
	player := GetSession(w, r)
	currentMatchResponse := SessionResponse{}
	if player == nil {
		return
	} else if player.GetMatch() == nil {
		log.Println("Found session,", player.Name())
		currentMatchResponse = SessionResponse{
			Credentials: Credentials{Username: player.Name()},
		}
	} else {
		currentMatchResponse = SessionResponse{
			Credentials: Credentials{Username: player.Name()},
			InMatch:     true,
			Match:       currentMatchFromMatch(player.GetMatch()),
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(currentMatchResponse); err != nil {
		log.Println(err)
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func isValidUsername(u string) bool {
	if u == "" || len(u) > maxUsernameLen {
		return false
	}
	if strings.TrimSpace(u) == "" {
		return false
	}
	for _, r := range u {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func newSession(w http.ResponseWriter, r *http.Request) {
	tracer := opentracing.GlobalTracer()
	SessionSpan := tracer.StartSpan("POSTSession")
	defer SessionSpan.Finish()
	r.Body = http.MaxBytesReader(w, r.Body, maxSessionBodyBytes)
	var creds Credentials
	err := json.NewDecoder(r.Body).Decode(&creds)
	if err != nil {
		log.Println("Bad request", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	} else if creds.Username == "" {
		log.Println("Missing username")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("Missing username"))
		return
	} else if !isValidUsername(creds.Username) {
		log.Println("Invalid username")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("Invalid username"))
		return
	}
	newTokenSpan := tracer.StartSpan(
		"NewToken",
		opentracing.ChildOf(SessionSpan.Context()),
	)
	sessionToken, err := uuid.NewV4()
	newTokenSpan.Finish()
	if err != nil {
		log.Println("Failed to generate session token")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	sessionTokenStr := sessionToken.String()
	newPlayerSpan := tracer.StartSpan(
		"NewPlayer",
		opentracing.ChildOf(SessionSpan.Context()),
	)
	player := matchserver.NewPlayer(creds.Username)
	newPlayerSpan.Finish()
	err = sessionCache.Put(sessionTokenStr, player)
	if err != nil {
		log.Println("Failed to store session token in sessionCache")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     "session_token",
		Value:    sessionTokenStr,
		Path:     "/",
		Expires:  time.Now().Add(1800 * time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

// GetSession credit to https://www.sohamkamani.com/blog/2018/03/25/golang-session-authentication/
func GetSession(w http.ResponseWriter, r *http.Request) *matchserver.Player {
	tracer := opentracing.GlobalTracer()
	getSessionSpan := tracer.StartSpan("GetSession")
	defer getSessionSpan.Finish()
	c, err := r.Cookie("session_token")
	if err != nil {
		if err == http.ErrNoCookie {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("Missing session_token"))
			return nil
		}
		log.Println("ERROR", err)
		w.WriteHeader(http.StatusBadRequest)
		return nil
	}
	sessionToken := c.Value
	getTokenSpan := tracer.StartSpan(
		"GetToken",
		opentracing.ChildOf(getSessionSpan.Context()),
	)
	player, err := sessionCache.Get(sessionToken)
	getTokenSpan.Finish()
	if err != nil || player == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return nil
	}
	return player
}

// CurrentMatch serializable struct to bring client up to speed
type CurrentMatch struct {
	BlackName                   string
	WhiteName                   string
	MaxTimeMs                   int64
	BlackRemainingTimeMs        int64
	WhiteRemainingTimeMs        int64
	Board                       model.SerializableBoard
	Turn                        model.Color
	GameOver                    bool
	Result                      model.GameResult
	PreviousMove                model.Move
	PreviousMover               model.Piece
	BlackKing                   model.Piece
	WhiteKing                   model.Piece
	WhitePieces                 map[model.PieceType]uint8
	BlackPieces                 map[model.PieceType]uint8
	PositionHistory             map[string]uint8
	TurnsSinceCaptureOrPawnMove uint8
	RequestedDraw               bool
	RequestedDrawName           string
}

// SessionResponse serializable struct to send client's session
type SessionResponse struct {
	Credentials Credentials
	InMatch     bool
	Match       CurrentMatch
}

func currentMatchFromMatch(match *matchserver.Match) CurrentMatch {
	requestedDraw := match.GetRequestedDraw() != nil
	requestedDrawName := ""
	if requestedDraw {
		requestedDrawName = match.GetRequestedDraw().Name()
	}
	previousMoverPtr := match.Game.PreviousMover()
	previousMover := model.Piece{}
	if previousMoverPtr != nil {
		previousMover = *previousMoverPtr
	}
	return CurrentMatch{
		BlackName:                   match.PlayerName(model.Black),
		WhiteName:                   match.PlayerName(model.White),
		MaxTimeMs:                   match.MaxTimeMs(),
		BlackRemainingTimeMs:        match.PlayerRemainingTimeMs(model.Black),
		WhiteRemainingTimeMs:        match.PlayerRemainingTimeMs(model.White),
		Board:                       match.Game.GetSerializableBoard(),
		Turn:                        match.Game.Turn(),
		GameOver:                    match.Game.GameOver(),
		Result:                      match.Game.Result(),
		PreviousMove:                match.Game.PreviousMove(),
		PreviousMover:               previousMover,
		BlackKing:                   *match.Game.BlackKing(),
		WhiteKing:                   *match.Game.WhiteKing(),
		WhitePieces:                 match.Game.WhitePieces(),
		BlackPieces:                 match.Game.BlackPieces(),
		PositionHistory:             match.Game.PositionHistory(),
		TurnsSinceCaptureOrPawnMove: match.Game.TurnsSinceCaptureOrPawnMove(),
		RequestedDraw:               requestedDraw,
		RequestedDrawName:           requestedDrawName,
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

// WriteHeader and record the status for instrumentation
func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// rateLimiterMiddleware handles the request by first blocking until the rate
// limiter says it is acceptable to proceed.
func rateLimiterMiddleware(handler http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-rateLimiter:
			handler.ServeHTTP(w, r)
		case <-time.After(maxTimeToWaitForRateLimiter):
			// TODO once we add per-session rate limiting we should consider a
			// different status code for this global rate limiting.
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}
}

// prometheusMiddleware handles the request by passing it to the real
// handler and creating time series with the request details
func prometheusMiddleware(routeLabel string, handler http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := statusWriter{ResponseWriter: w, status: http.StatusOK}
		handler.ServeHTTP(&sw, r)
		duration := time.Since(start)
		gatewayResponseMetric.WithLabelValues(
			routeLabel, r.Method, fmt.Sprintf("%d", sw.status)).Inc()
		gatewayResponseDurationMetric.WithLabelValues(routeLabel, r.Method,
			fmt.Sprintf("%d", sw.status)).Observe(duration.Seconds())
	}
}

// SetQuiet logging
func SetQuiet() {
	log.SetOutput(io.Discard)
}

